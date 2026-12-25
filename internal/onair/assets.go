package onair

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/encguard"
	"github.com/braedonsaunders/ether/internal/store"
	"golang.org/x/image/font/opentype"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

const assetLimit = 32 << 20

func (s *Service) putAsset(ctx context.Context, name, kind, license, mime string, b []byte) (Asset, error) {
	return s.putAssetWithFacts(ctx, name, kind, license, mime, b, nil)
}

func (s *Service) putAssetWithFacts(ctx context.Context, name, kind, license, mime string, b []byte, facts *assetFacts) (Asset, error) {
	a, stored, content := s.assetUpload(ctx, name, kind, license, mime, b)
	if facts == nil {
		facts = s.probeAssetFacts(ctx, kind, b, "")
	}
	s.assetMu.Lock()
	defer s.assetMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return a, err
	}
	defer tx.Rollback()
	if err := s.writeUploadedAsset(ctx, tx, a, stored, content, b, facts); err != nil {
		return a, err
	}
	if err = tx.Commit(); err != nil {
		return a, err
	}
	if stored == "db" {
		s.announceAssets(ctx)
	}
	return s.AssetMetadata(ctx, a.Digest)
}

func (s *Service) assetUpload(ctx context.Context, name, kind, license, mime string, b []byte) (Asset, string, []byte) {
	sum := sha256.Sum256(b)
	asset := Asset{Digest: hex.EncodeToString(sum[:]), Name: name, Kind: kind, License: license, Size: int64(len(b)), MIME: mime}
	stored, content, _ := s.newContent(ctx, func() ([]byte, error) { return b, nil })
	return asset, stored, content
}

func (s *Service) writeUploadedAsset(ctx context.Context, tx *sql.Tx, a Asset, stored string, content, b []byte, facts *assetFacts) error {
	// The file must be durable before its row becomes visible.
	if _, _, err := s.blobs.Put(a.Digest, bytes.NewReader(b)); err != nil {
		return err
	}
	var duration any
	var width, height int
	if facts != nil {
		duration, width, height = facts.durationMS, facts.width, facts.height
	}
	// A reel-only upload can be adopted into the Library without touching its
	// clip references or making a second copy of the bytes.
	res, e := tx.ExecContext(ctx, `INSERT INTO onair_assets(digest,kind,name,mime,size,license,content,created_at,stored,duration_ms,width,height)
        VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(digest) DO UPDATE SET
        kind=excluded.kind,
        name=CASE WHEN onair_assets.kind='reel' THEN excluded.name ELSE onair_assets.name END,
        mime=CASE WHEN onair_assets.kind='reel' THEN excluded.mime ELSE onair_assets.mime END,
        license=CASE WHEN onair_assets.kind='reel' THEN excluded.license ELSE onair_assets.license END,
        width=CASE WHEN onair_assets.duration_ms IS NULL THEN excluded.width ELSE onair_assets.width END,
        height=CASE WHEN onair_assets.duration_ms IS NULL THEN excluded.height ELSE onair_assets.height END,
        duration_ms=COALESCE(onair_assets.duration_ms,excluded.duration_ms)
        WHERE onair_assets.kind=excluded.kind OR (onair_assets.kind='reel' AND onair_assets.stored<>'link')`,
		a.Digest, a.Kind, a.Name, a.MIME, a.Size, a.License, content, time.Now().Unix(), stored, duration, width, height)
	if e != nil {
		return e
	}
	if n, e := res.RowsAffected(); e != nil {
		return e
	} else if n == 0 {
		return assetProblem{copy: assetTypeConflict}
	}
	return s.recordReplica(ctx, tx, a.Digest)
}

// AssetMetadata reads one asset's stored facts by digest: a single indexed row,
// with no usage scan, no content read and no probing. Duration is 0 until the
// asset has been probed.
func (s *Service) AssetMetadata(ctx context.Context, digest string) (Asset, error) {
	a := Asset{Digest: digest, UsedBy: []string{}}
	e := s.db.QueryRowContext(ctx, "SELECT name,kind,size,license,mime,source,attribution,COALESCE(duration_ms,0),width,height FROM onair_assets WHERE digest=?", digest).Scan(&a.Name, &a.Kind, &a.Size, &a.License, &a.MIME, &a.Source, &a.Attribution, &a.DurationMS, &a.Width, &a.Height)
	if errors.Is(e, sql.ErrNoRows) {
		return Asset{}, ErrNotFound
	}
	if e != nil {
		return Asset{}, e
	}
	a.URL = "/ether/api/onair/assets/" + a.Digest
	return a, nil
}
func (s *Service) UploadAsset(ctx context.Context, name, kind, license string, r io.Reader) (Asset, error) {
	b, mime, facts, err := s.prepareAssetUpload(ctx, kind, license, r)
	if err != nil {
		return Asset{}, err
	}
	return s.putAssetWithFacts(ctx, name, kind, license, mime, b, facts)
}

func (s *Service) validateAssetUpload(ctx context.Context, kind, license string, r io.Reader) ([]byte, string, error) {
	b, mime, _, err := s.prepareAssetUpload(ctx, kind, license, r)
	return b, mime, err
}

func (s *Service) prepareAssetUpload(ctx context.Context, kind, license string, r io.Reader) ([]byte, string, *assetFacts, error) {
	b, e := io.ReadAll(io.LimitReader(r, assetLimit+1))
	if e != nil {
		return nil, "", nil, e
	}
	if len(b) == 0 || len(b) > assetLimit {
		return nil, "", nil, fmt.Errorf("asset must be between 1 byte and 32 MB")
	}
	mime := http.DetectContentType(b)
	facts := &assetFacts{}
	switch kind {
	case "font":
		if strings.TrimSpace(license) == "" {
			return nil, "", nil, fmt.Errorf("font licence required")
		}
		if _, e = opentype.Parse(b); e != nil {
			return nil, "", nil, e
		}
		mime = "font/ttf"
	case "image":
		if isSVGDocument(b) {
			if _, _, e = artwork.NewSVGRasterizer().Rasterize(ctx, "onair-upload", b, artwork.RasterOptions{}); e != nil {
				e = fmt.Errorf("this SVG uses features Ether can't draw safely (embedded images, styles, text or scripts, or it is too large); export it as a PNG or JPG and upload that")
			}
			mime = "image/svg+xml"
		} else {
			var c image.Config
			c, _, e = image.DecodeConfig(bytes.NewReader(b))
			if e == nil && (c.Width < 1 || c.Height < 1 || c.Width > 4096 || c.Height > 4096 || int64(c.Width)*int64(c.Height) > 16<<20) {
				e = fmt.Errorf("image exceeds 4096 pixels or 16 megapixels")
			}
			if e == nil {
				_, _, e = image.Decode(bytes.NewReader(b))
				facts.width, facts.height = c.Width, c.Height
			}
		}
		if e != nil {
			return nil, "", nil, e
		}
	case "audio", "video":
		if s.o.Probe == nil {
			return nil, "", nil, fmt.Errorf("media probe unavailable")
		}
		f, e := os.CreateTemp(s.o.Dir, ".probe-*")
		if e != nil {
			return nil, "", nil, e
		}
		defer os.Remove(f.Name())
		if _, e = f.Write(b); e != nil {
			f.Close()
			return nil, "", nil, e
		}
		f.Close()
		// Lossless owner stings have a separate, explicitly selected demuxer.
		// The general media probe whitelist remains unchanged.
		if kind == "audio" {
			format := ""
			if len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WAVE" {
				format = "wav"
			}
			if len(b) >= 12 && string(b[:4]) == "FORM" && (string(b[8:12]) == "AIFF" || string(b[8:12]) == "AIFC") {
				format = "aiff"
			}
			if len(b) >= 4 && string(b[:4]) == "fLaC" {
				format = "flac"
			}
			if format != "" {
				audio, err := s.extractAssetAudio(ctx, f.Name(), format)
				if err != nil {
					return nil, "", nil, err
				}
				b, mime = audio, "audio/mp4"
				if e = os.WriteFile(f.Name(), b, 0600); e != nil {
					return nil, "", nil, e
				}
			}
		}
		info, e := s.o.Probe(ctx, f.Name())
		if e != nil {
			return nil, "", nil, assetProblem{copy: unreadableAsset}
		}
		if info == nil || info.Duration <= 0 || info.Duration > 30*time.Second {
			return nil, "", nil, fmt.Errorf("asset duration must be at most 30 seconds")
		}
		found := false
		for _, st := range info.Streams {
			if st.Type == kind {
				found = true
			}
		}
		if !found {
			return nil, "", nil, fmt.Errorf("asset has no %s stream", kind)
		}
		if kind == "audio" && info.Video() != nil {
			// A sound and a video have one digest each for their actual
			// bytes. Strip the video track so sound pickers and previews
			// can use this upload independently of the original video.
			audio, err := s.extractAssetAudio(ctx, f.Name(), "")
			if err != nil {
				return nil, "", nil, err
			}
			b, mime = audio, "audio/mp4"
			if e = os.WriteFile(f.Name(), b, 0600); e != nil {
				return nil, "", nil, e
			}
			info, e = s.o.Probe(ctx, f.Name())
			if e != nil || info == nil || info.Duration <= 0 {
				return nil, "", nil, assetProblem{copy: soundUnavailable}
			}
		}
		facts = mediaAssetFacts(info)
	default:
		return nil, "", nil, fmt.Errorf("unknown asset kind")
	}
	return b, mime, facts, nil
}

func (s *Service) extractAssetAudio(ctx context.Context, input, format string) ([]byte, error) {
	ffmpeg := ""
	if s.o.FFmpeg != nil {
		ffmpeg = s.o.FFmpeg()
	} else if format == "" {
		ffmpeg, _ = exec.LookPath("ffmpeg")
	}
	if ffmpeg == "" {
		return nil, fmt.Errorf("audio conversion unavailable")
	}
	out := input + ".m4a"
	defer os.Remove(out)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y", "-protocol_whitelist", "file"}
	if format != "" {
		args = append(args, "-format_whitelist", format, "-f", format)
	} else {
		args = append(args, "-format_whitelist", "matroska,webm,mov,avi,mpegts,asf,mpeg,mpegvideo,ogg,flv,mp3")
	}
	args = append(args, "-i", input, "-map", "0:a:0", "-vn", "-t", "31", "-ac", "2", "-ar", "48000", "-c:a", "aac", "-b:a", "192k", "-threads", "1", out)
	if err := encguard.Guard(exec.CommandContext(ctx, ffmpeg, args...)).Run(); err != nil {
		return nil, assetProblem{copy: soundUnavailable}
	}
	return os.ReadFile(out)
}

type assetFacts struct {
	durationMS    int64
	width, height int
}

func mediaAssetFacts(info *core.MediaInfo) *assetFacts {
	facts := &assetFacts{durationMS: info.Duration.Milliseconds()}
	if st := info.Video(); st != nil {
		facts.width, facts.height = st.Width, st.Height
	}
	return facts
}

func (s *Service) Assets(ctx context.Context) ([]Asset, error) {
	rows, e := s.db.QueryContext(ctx, "SELECT digest,name,kind,size,license,mime,source,attribution,COALESCE(duration_ms,0),width,height FROM onair_assets ORDER BY created_at")
	if e != nil {
		return nil, e
	}
	out := []Asset{}
	for rows.Next() {
		var a Asset
		if e = rows.Scan(&a.Digest, &a.Name, &a.Kind, &a.Size, &a.License, &a.MIME, &a.Source, &a.Attribution, &a.DurationMS, &a.Width, &a.Height); e != nil {
			rows.Close()
			return nil, e
		}
		a.URL = "/ether/api/onair/assets/" + a.Digest
		out = append(out, a)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return nil, e
	}
	for i := range out {
		out[i].UsedBy, e = s.assetUsage(ctx, out[i].Digest)
		if e != nil {
			return nil, e
		}
	}
	return s.importAssets(ctx, out)
}
func (s *Service) assetUsage(ctx context.Context, d string) ([]string, error) {
	channels, err := s.channelAssetRefs(ctx, s.db)
	if err != nil {
		return nil, err
	}
	query := `SELECT look_id FROM onair_look_assets WHERE digest=?
        UNION SELECT reel_id FROM onair_reel_clips WHERE source_digest=?`
	args := []any{d, d}
	if channels != "" {
		query += " UNION SELECT channel_id FROM " + channels + " WHERE digest=?"
		args = append(args, d)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *Service) DeleteAsset(ctx context.Context, d string) error {
	s.cancelImport(d)
	pending, err := s.db.ExecContext(ctx, "DELETE FROM onair_imports WHERE id=? AND reel_id=''", d)
	if err != nil {
		return err
	}
	if n, _ := pending.RowsAffected(); n > 0 {
		return nil
	}
	s.assetMu.Lock()
	defer s.assetMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockReelBudget(ctx, tx); err != nil {
		return err
	}
	var exists int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM onair_assets WHERE digest=?", d).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return ErrNotFound
	}
	if err = s.deleteUnusedAsset(ctx, tx, d, false); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM onair_assets WHERE digest=?", d).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return ErrUsed
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.removeUnreferenced(ctx, d)
	return nil
}

func (s *Service) deleteUnusedAsset(ctx context.Context, tx *sql.Tx, d string, reelOnly bool) error {
	query := `DELETE FROM onair_assets WHERE digest=?
        AND NOT EXISTS(SELECT 1 FROM onair_look_assets WHERE digest=?)
        AND NOT EXISTS(SELECT 1 FROM onair_reel_clips WHERE source_digest=?)`
	args := []any{d, d, d}
	if reelOnly {
		query += " AND kind='reel'"
	}
	channels, err := s.channelAssetRefs(ctx, tx)
	if err != nil {
		return err
	}
	if channels != "" {
		query += " AND NOT EXISTS(SELECT 1 FROM " + channels + " WHERE digest=?)"
		args = append(args, d)
	}
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n > 0 {
		_, err = tx.ExecContext(ctx, "DELETE FROM onair_asset_replicas WHERE digest=?", d)
		return err
	}
	return nil
}

// Live TV is optional in component-only databases. A bare channel table
// without the Live TV migrations can still expose its top-level overrides.
func (s *Service) channelAssetRefs(ctx context.Context, q lookAssetQueryer) (string, error) {
	var index, channels bool
	query := `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='livetv_channel_assets'),
        EXISTS(SELECT 1 FROM sqlite_master WHERE name='livetv_channels')`
	fallback := "(SELECT c.id AS channel_id,a.value AS digest FROM livetv_channels c,json_each(c.data,'$.look.momentAssets') a)"
	if store.DialectOf(s.db) == store.Postgres {
		query = "SELECT to_regclass('livetv_channel_assets') IS NOT NULL,to_regclass('livetv_channels') IS NOT NULL"
		fallback = "(SELECT c.id AS channel_id,a.value AS digest FROM livetv_channels c,jsonb_each_text(c.data::jsonb->'look'->'momentAssets') a)"
	}
	if err := q.QueryRowContext(ctx, query).Scan(&index, &channels); err != nil {
		return "", err
	}
	if index {
		return "livetv_channel_assets", nil
	}
	if channels {
		return fallback, nil
	}
	return "", nil
}

// putReelAsset stores one physical source per digest. The clip inserts
// its reference in the same transaction as budget admission.
func (s *Service) putReelAsset(ctx context.Context, name, path, digest string, size int64, attach ...func(*sql.Tx) error) (Asset, error) {
	a := Asset{Digest: digest, Name: name, Kind: "reel", Size: size, MIME: "video/mp4", UsedBy: []string{}}
	s.assetMu.Lock()
	defer s.assetMu.Unlock()
	stored, content, err := s.newContent(ctx, func() ([]byte, error) { return os.ReadFile(path) })
	if err != nil {
		return a, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return a, err
	}
	defer tx.Rollback()
	if err = lockReelBudget(ctx, tx); err != nil {
		return a, err
	}
	if err = s.blobs.PutFile(digest, path); err != nil {
		return a, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO onair_assets(digest,kind,name,mime,size,license,content,created_at,stored)
        VALUES(?,'reel',?,'video/mp4',?,'',?,?,?) ON CONFLICT(digest) DO NOTHING`,
		digest, name, size, content, time.Now().Unix(), stored); err != nil {
		return a, err
	}
	if err = s.recordReplica(ctx, tx, digest); err != nil {
		return a, err
	}
	for _, add := range attach {
		if err = add(tx); err != nil {
			return a, err
		}
	}
	reserved, err := tx.ExecContext(ctx, `INSERT INTO onair_reel_sources(digest,size)
        SELECT ?,? WHERE EXISTS(SELECT 1 FROM onair_reel_clips WHERE source_digest=?)
        ON CONFLICT(digest) DO NOTHING`, digest, size, digest)
	if err != nil {
		return a, err
	}
	if n, err := reserved.RowsAffected(); err != nil {
		return a, err
	} else if n > 0 {
		var used int64
		if err = tx.QueryRowContext(ctx, "SELECT CAST(v AS BIGINT) FROM onair_settings WHERE k='reel_bytes'").Scan(&used); err != nil {
			return a, err
		}
		if used+size > 5<<30 {
			return a, fmt.Errorf("5 GB reel budget exceeded")
		}
		if _, err = tx.ExecContext(ctx, "UPDATE onair_settings SET v=CAST(? AS TEXT) WHERE k='reel_bytes'", used+size); err != nil {
			return a, err
		}
	}
	if err = tx.Commit(); err != nil {
		return a, err
	}
	if stored == "db" {
		s.announceAssets(ctx)
	}
	return a, nil
}

func lockReelBudget(ctx context.Context, tx *sql.Tx) error {
	// An update locks the singleton on SQLite and PostgreSQL.
	_, err := tx.ExecContext(ctx, "UPDATE onair_settings SET v=v WHERE k='reel_bytes'")
	return err
}

// isSVGDocument reports whether b is an SVG document: XML text whose root
// is <svg>. A raster file is never one, even when its metadata quotes SVG
// (design tools keep the source SVG or XMP in a PNG text chunk), and the
// file name is not trusted.
func isSVGDocument(b []byte) bool {
	if strings.HasPrefix(http.DetectContentType(b), "image/") {
		return false
	}
	head := bytes.TrimLeft(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")), " \t\r\n")
	if !bytes.HasPrefix(head, []byte("<")) {
		return false
	}
	return bytes.Contains(bytes.ToLower(head[:min(4096, len(head))]), []byte("<svg"))
}
