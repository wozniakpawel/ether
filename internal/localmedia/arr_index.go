package localmedia

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
)

// ArrScanRow keeps the index facts separate from the source media payload.
// The latter is decoded only when the scanner emits a changed file.
type ArrScanRow struct {
	scan.IndexedFile
	Payload []byte
}

type arrScanIndex struct {
	db   *sql.DB
	path string
}

func newArrScanIndex(ctx context.Context) (*arrScanIndex, error) {
	file, err := os.CreateTemp("", "ether-arr-scan-*.sqlite")
	if err != nil {
		return nil, err
	}
	name := file.Name()
	if err := file.Close(); err != nil {
		_ = os.Remove(name)
		return nil, err
	}
	db, err := sql.Open("sqlite", arrIndexURI(name)+"?_pragma=journal_mode(OFF)&_pragma=cache_size(-2048)&_pragma=temp_store(FILE)")
	if err != nil {
		_ = os.Remove(name)
		return nil, err
	}
	db.SetMaxOpenConns(1)
	idx := &arrScanIndex{db: db, path: name}
	_, err = db.ExecContext(ctx, `
		CREATE TABLE files (
			rel TEXT PRIMARY KEY, dir TEXT NOT NULL, key TEXT NOT NULL, size INTEGER NOT NULL,
			previous TEXT NOT NULL, disk TEXT NOT NULL, revision TEXT NOT NULL, payload BLOB NOT NULL, reused INTEGER NOT NULL
		);
		CREATE INDEX files_dir ON files(dir,rel);
		CREATE INDEX files_key ON files(key);
		CREATE INDEX files_disk ON files(disk);
		CREATE TABLE folders (path TEXT PRIMARY KEY, stamp TEXT NOT NULL);
		CREATE TABLE title_folders (source TEXT NOT NULL, id INTEGER NOT NULL, path TEXT NOT NULL, PRIMARY KEY(source,id,path));
		CREATE TABLE titles (source TEXT NOT NULL, id INTEGER NOT NULL, revision INTEGER NOT NULL, PRIMARY KEY(source,id));
		CREATE TABLE contributions (
			source TEXT NOT NULL, id INTEGER NOT NULL, rel TEXT NOT NULL, dir TEXT NOT NULL,
			key TEXT NOT NULL, size INTEGER NOT NULL, previous TEXT NOT NULL, disk TEXT NOT NULL,
			revision TEXT NOT NULL, payload BLOB NOT NULL, reused INTEGER NOT NULL
		);
		CREATE INDEX title_contributions ON contributions(source,id);
		CREATE TABLE aliases (target TEXT NOT NULL, rel TEXT NOT NULL, PRIMARY KEY(target,rel));
		CREATE TABLE title_rejections (
			source TEXT NOT NULL,id INTEGER NOT NULL,rel TEXT NOT NULL,target TEXT NOT NULL,broken INTEGER NOT NULL
		);
		CREATE INDEX title_rejections_title ON title_rejections(source,id);
		CREATE TABLE rejections (rel TEXT PRIMARY KEY,target TEXT NOT NULL,broken INTEGER NOT NULL);
 CREATE TABLE changed_dirs (dir TEXT PRIMARY KEY);
	`)
	if err != nil {
		idx.close()
		return nil, err
	}
	return idx, nil
}

func arrIndexURI(name string) string {
	path := filepath.ToSlash(name)
	if filepath.VolumeName(name) != "" && !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path, OmitHost: true}).String()
}

func (idx *arrScanIndex) close() {
	_ = idx.db.Close()
	_ = os.Remove(idx.path)
}

func (idx *arrScanIndex) fill(ctx context.Context, previous *arrScanIndex, checkPaths bool, fill func(ArrScanWriter) error) error {
	if previous != nil {
		if _, err := idx.db.ExecContext(ctx, `ATTACH DATABASE ? AS previous`, arrIndexURI(previous.path)+"?mode=ro"); err != nil {
			return err
		}
		defer func() { _, _ = idx.db.ExecContext(context.WithoutCancel(ctx), `DETACH DATABASE previous`) }()
	}
	tx, err := idx.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if previous != nil {
		if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE dirty_folders (path TEXT PRIMARY KEY)`); err != nil {
			return err
		}
		if checkPaths {
			if err := previous.visitFolders(ctx, func(path, stamp string) error {
				if stamp != "" && stamp == arrFolderStamp(path) {
					return nil
				}
				_, err := tx.ExecContext(ctx, `INSERT INTO dirty_folders VALUES(?)`, path)
				return err
			}); err != nil {
				return err
			}
		}
		var globalDirty bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM previous.title_folders f
			JOIN dirty_folders d ON d.path=f.path WHERE f.source='')`).Scan(&globalDirty)
		if err != nil {
			return err
		}
		if globalDirty {
			previous = nil
		}
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO contributions(source,id,rel,dir,key,size,previous,disk,revision,payload,reused)
		VALUES(?,?,?,?,?,?,?,?,?,?,0)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	var currentSource string
	var currentID int64
	watched := make(map[string]bool)
	titleWatched := make(map[string]bool)
	recordWatch := func(source string, id int64, path string) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO title_folders VALUES(?,?,?) ON CONFLICT DO NOTHING`, source, id, path)
		if err != nil || watched[path] {
			return err
		}
		if len(watched) >= 1024 {
			clear(watched)
		}
		watched[path] = true
		_, err = tx.ExecContext(ctx, `INSERT INTO folders(path,stamp) VALUES(?,?) ON CONFLICT(path) DO NOTHING`, path, arrFolderStamp(path))
		return err
	}
	writer := ArrScanWriter{
		Title: func(source string, id, revision int64) (bool, error) {
			currentSource, currentID = source, id
			clear(titleWatched)
			if _, err := tx.ExecContext(ctx, `INSERT INTO titles VALUES(?,?,?)`, source, id, revision); err != nil {
				return false, err
			}
			if previous == nil {
				return false, nil
			}
			var same bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM previous.titles
				WHERE source=? AND id=? AND revision=? AND NOT EXISTS (
					SELECT 1 FROM previous.title_folders f JOIN dirty_folders d ON d.path=f.path
					WHERE f.source=previous.titles.source AND f.id=previous.titles.id))`, source, id, revision).Scan(&same)
			if err != nil || !same {
				return false, err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO title_folders SELECT * FROM previous.title_folders WHERE source=? AND id=?`, source, id); err != nil {
				return false, err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO folders SELECT p.* FROM previous.title_folders f
				JOIN previous.folders p ON p.path=f.path WHERE f.source=? AND f.id=? ON CONFLICT DO NOTHING`, source, id); err != nil {
				return false, err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO title_rejections
				SELECT * FROM previous.title_rejections WHERE source=? AND id=? ORDER BY rowid`, source, id); err != nil {
				return false, err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO contributions
				SELECT source,id,rel,dir,key,size,previous,disk,revision,payload,1
				FROM previous.contributions WHERE source=? AND id=? ORDER BY rowid`, source, id)
			return err == nil, err
		},
		Add: func(rel string, row ArrScanRow) error {
			_, err := stmt.ExecContext(ctx, currentSource, currentID, rel, dirOf(rel), row.IndexKey, row.IndexedSize, row.PreviousPath, row.DiskRelPath, row.IndexRevision, row.Payload)
			return err
		},
		Reject: func(rel, target string, cause error) error {
			if !errors.Is(cause, scan.ErrLinkOutside) {
				target = ""
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO title_rejections VALUES(?,?,?,?,?)`, currentSource, currentID, rel, target, b2i(errors.Is(cause, fs.ErrNotExist)))
			return err
		},
		AddAlias: func(target, rel string) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO aliases VALUES(?,?) ON CONFLICT DO NOTHING`, target, rel)
			return err
		},
		Aliases: func(target string) ([]string, error) {
			rows, err := tx.QueryContext(ctx, `SELECT rel FROM aliases WHERE target=?`, target)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var out []string
			for rows.Next() {
				var rel string
				if err := rows.Scan(&rel); err != nil {
					return nil, err
				}
				out = append(out, rel)
			}
			return out, rows.Err()
		},
		ObserveDir: func(path string) error {
			if titleWatched[path] {
				return nil
			}
			if len(titleWatched) >= 1024 {
				clear(titleWatched)
			}
			titleWatched[path] = true
			return recordWatch(currentSource, currentID, path)
		},
		ObserveShared: func(path string) error { return recordWatch("", 0, path) },
	}
	if err := fill(writer); err != nil {
		return err
	}
	if previous != nil {
		// The mount alias index is shared by all titles. A reused title still
		// depends on every directory used to discover those aliases.
		if _, err := tx.ExecContext(ctx, `INSERT INTO title_folders SELECT * FROM previous.title_folders WHERE source='' ON CONFLICT DO NOTHING;
			INSERT INTO folders SELECT p.* FROM previous.title_folders f JOIN previous.folders p ON p.path=f.path
			WHERE f.source='' ON CONFLICT DO NOTHING`); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO files SELECT rel,dir,key,size,previous,disk,revision,payload,reused FROM contributions ORDER BY rowid`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO rejections SELECT rel,target,broken FROM title_rejections ORDER BY rowid`); err != nil {
		return err
	}
	return tx.Commit()
}

func (idx *arrScanIndex) queueMatching(ctx context.Context, dirs map[string]bool) error {
	tx, err := idx.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for dir := range dirs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO changed_dirs VALUES(?) ON CONFLICT DO NOTHING`, dir); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (idx *arrScanIndex) selectMatchingDir(ctx context.Context, dir string) error {
	_, err := idx.db.ExecContext(ctx, `INSERT INTO changed_dirs VALUES(?) ON CONFLICT DO NOTHING`, dir)
	return err
}

func (idx *arrScanIndex) matchDirectoryPage(ctx context.Context, after string, first bool) ([]string, error) {
	rows, err := idx.db.QueryContext(ctx, `SELECT dir FROM changed_dirs WHERE dir>? OR ?=1 ORDER BY dir LIMIT 64`, after, b2i(first))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	dirs := make([]string, 0, 64)
	for rows.Next() {
		var dir string
		if err := rows.Scan(&dir); err != nil {
			return nil, err
		}
		dirs = append(dirs, dir)
	}
	return dirs, rows.Err()
}

func (idx *arrScanIndex) Directory(ctx context.Context, dir string) (map[string]scan.IndexedFile, error) {
	rows, err := idx.db.QueryContext(ctx, `SELECT rel,key,size,previous,disk,revision,reused FROM files WHERE dir=?`, dir)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out map[string]scan.IndexedFile
	for rows.Next() {
		var rel string
		var f scan.IndexedFile
		if err := rows.Scan(&rel, &f.IndexKey, &f.IndexedSize, &f.PreviousPath, &f.DiskRelPath, &f.IndexRevision, &f.Reused); err != nil {
			return nil, err
		}
		if out == nil {
			out = map[string]scan.IndexedFile{}
		}
		out[rel] = f
	}
	return out, rows.Err()
}

func (idx *arrScanIndex) Page(ctx context.Context, dir, after string, limit int) ([]scan.IndexedEntry, error) {
	rows, err := idx.db.QueryContext(ctx, `SELECT rel,key,size,previous,disk,revision,reused FROM files
		WHERE dir=? AND rel>? ORDER BY rel LIMIT ?`, dir, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []scan.IndexedEntry // Nearly all folders hold far fewer files than limit.
	for rows.Next() {
		var e scan.IndexedEntry
		if err := rows.Scan(&e.RelPath, &e.IndexKey, &e.IndexedSize, &e.PreviousPath, &e.DiskRelPath, &e.IndexRevision, &e.Reused); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (idx *arrScanIndex) NextDirectory(ctx context.Context, after string) (string, bool, error) {
	var dir string
	err := idx.db.QueryRowContext(ctx, `SELECT dir FROM files WHERE dir>? ORDER BY dir LIMIT 1`, after).Scan(&dir)
	return dir, err == nil, ignoreNoRows(err)
}

func (idx *arrScanIndex) Record(ctx context.Context, rel string) (scan.IndexedFile, error) {
	var f scan.IndexedFile
	err := idx.db.QueryRowContext(ctx, `SELECT key,size,previous,disk,revision FROM files WHERE rel=?`, rel).
		Scan(&f.IndexKey, &f.IndexedSize, &f.PreviousPath, &f.DiskRelPath, &f.IndexRevision)
	return f, ignoreNoRows(err)
}

// OnDisk reports a file that the Arr lists under this or another name.
func (idx *arrScanIndex) OnDisk(ctx context.Context, disk string) (bool, error) {
	var listed bool
	err := idx.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM files WHERE disk=?)`, disk).Scan(&listed)
	return listed, err
}

func (idx *arrScanIndex) Unique(ctx context.Context, key string) (bool, error) {
	var n int
	err := idx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM files WHERE key=? LIMIT 2) candidates`, key).Scan(&n)
	return n == 1, err
}

func (idx *arrScanIndex) info(ctx context.Context, rel string, decode func([]byte, bool) (identify.ArrInfo, error), media bool) (identify.ArrInfo, error) {
	var payload []byte
	err := idx.db.QueryRowContext(ctx, `SELECT payload FROM files WHERE rel=?`, rel).Scan(&payload)
	if err != nil {
		return identify.ArrInfo{}, ignoreNoRows(err)
	}
	return decode(payload, media)
}

func ignoreNoRows(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

// ArrScanWriter stages scan rows and the filesystem directories that can
// invalidate their translated paths on the next poll.
type ArrScanWriter struct {
	Title         func(source string, id, revision int64) (bool, error)
	Add           func(string, ArrScanRow) error
	ObserveDir    func(string) error
	ObserveShared func(string) error
	AddAlias      func(string, string) error
	Reject        func(string, string, error) error
	Aliases       func(string) ([]string, error)
}

func arrFolderStamp(path string) string {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "missing"
	}
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d/%d", info.ModTime().UnixNano(), info.Mode())
}

var errArrFolderChanged = errors.New("Arr scan folder changed")

func (idx *arrScanIndex) foldersUnchanged(ctx context.Context) (bool, error) {
	err := idx.visitFolders(ctx, func(path, stamp string) error {
		if stamp == "" || stamp != arrFolderStamp(path) {
			return errArrFolderChanged
		}
		return nil
	})
	if errors.Is(err, errArrFolderChanged) {
		return false, nil
	}
	return err == nil, err
}

func (idx *arrScanIndex) visitFolders(ctx context.Context, visit func(path, stamp string) error) error {
	rows, err := idx.db.QueryContext(ctx, `SELECT path,stamp FROM folders`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var path, stamp string
		if err := rows.Scan(&path, &stamp); err != nil {
			return err
		}
		if err := visit(path, stamp); err != nil {
			return err
		}
	}
	return rows.Err()
}

// ArrRevision separates path mapping changes from an update to stored titles.
type ArrRevision struct {
	Mappings string
	Snapshot string
}
