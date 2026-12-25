package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/encguard"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
	_ "golang.org/x/image/webp"
)

// Owner uploads are durable source images, separate from disposable transforms.
func (a Source) ownerPath(key core.RatingKey, kind string) string {
	if a.OwnerDir == "" {
		return ""
	}
	return filepath.Join(a.OwnerDir, key.String()+"-"+kind)
}
func (a Source) ownerImage(ctx context.Context, key core.RatingKey, kind string) ([]byte, string) {
	path := a.selectedOwnerPath(ctx, key, kind)
	stamp := ownerFileStamp(path)
	if stamp != "" && path != a.ownerPath(key, kind) {
		stamp += "\x00" + path
	}
	return nil, stamp
}

func ownerFileStamp(p string) string {
	if p == "" {
		return ""
	}
	info, err := os.Stat(p)
	if err != nil || !info.Mode().IsRegular() || info.Size() > MaxImageBytes {
		return ""
	}
	return fmt.Sprintf("owner:%d:%d", info.ModTime().UnixNano(), info.Size())
}
func (a Source) Upload(ctx context.Context, req frontend.ArtworkRequest, kind string, data []byte, ct string) error {
	return a.upload(ctx, req, kind, data, ct, false)
}

func (a Source) upload(ctx context.Context, req frontend.ArtworkRequest, kind string, data []byte, ct string, initial bool) error {
	if err := a.checkArtworkUploader(req, kind); err != nil {
		return err
	}
	if req.Item.Kind() == core.KindPlaylist {
		if !validArtworkUpload(data, ct) {
			return core.ErrNotAvailable
		}
		return a.storePlaylistPoster(ctx, req, data, ct)
	}
	if a.OwnerEnabled != nil && !a.OwnerEnabled() {
		return core.ErrNotAvailable
	}
	if !manualArtworkKind(kind) {
		return core.ErrNotAvailable
	}

	if artworkCollectionKey(req.Item) {
		if initial || kind == frontend.ImageStill || a.ManualArtworkDB == nil || !validArtworkUpload(data, ct) {
			return core.ErrUnsupported
		}
		if _, err := a.collection(ctx, req); err != nil {
			return err
		}
		return a.uploadSharedArtwork(ctx, req.Item, kind, ownerArtworkRow{data, ct, a.ownerUploadStamp(data)}, false)
	}
	var (
		t   *core.Title
		err error
	)
	if req.Item.IsPluginKey() {
		if a.PluginItem == nil {
			return core.ErrNotFound
		}
		t, _, err = a.PluginItem(ctx, req.Viewer, req.Device, req.Item)
		if err != nil || t == nil || t.Key != req.Item {
			return core.ErrNotFound
		}
	} else if a.isPersonalKey(req.Item) {
		t, err = a.PersonalItem(ctx, req.Viewer, req.Device, req.Item)
		if err != nil || t == nil {
			return core.ErrNotFound
		}
	} else {
		t, err = a.title(ctx, req.Item)
		if err != nil || t == nil || !a.visible(ctx, req.Viewer, t) {
			return core.ErrNotFound
		}
	}
	if kind == frontend.ImageStill && t.Type != core.TypeEpisode || initial && (kind != frontend.ImageStill || t.ManualType != "episode") {
		return core.ErrUnsupported
	}
	if !validArtworkUpload(data, ct) {
		return core.ErrNotAvailable
	}
	if (req.Item.IsTitleKey() || t.Type == core.TypeSeason || t.Type == core.TypeEpisode) &&
		!req.Item.IsPluginKey() && !a.isPersonalKey(req.Item) && a.ManualArtworkDB != nil {
		return a.uploadSharedArtwork(ctx, req.Item, kind, ownerArtworkRow{data, ct, a.ownerUploadStamp(data)}, initial)
	}
	if kind == frontend.ImageLogo {
		return core.ErrNotAvailable
	}
	p := a.ownerPath(req.Item, kind)
	if p == "" {
		return core.ErrNotAvailable
	}
	if err := os.MkdirAll(a.OwnerDir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(a.OwnerDir, ".upload-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), p); err != nil {
		return err
	}
	ownerFolder(a.OwnerDir).add(filepath.Base(p))
	return nil
}

func validArtworkUpload(data []byte, ct string) bool {
	if len(data) == 0 || len(data) > MaxImageBytes || (ct != "image/jpeg" && ct != "image/png" && ct != "image/webp") || http.DetectContentType(data) != ct {
		return false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	return err == nil && cfg.Width > 0 && cfg.Height > 0 && int64(cfg.Width)*int64(cfg.Height) <= 40000000
}

func (a Source) checkArtworkUploader(req frontend.ArtworkRequest, kind string) error {
	if req.Viewer == nil || req.Viewer.Delegated {
		return core.ErrUnauthorized
	}
	if req.Item.Kind() == core.KindPlaylist && kind == frontend.ImagePoster {
		return nil
	}
	if !req.Viewer.IsOwner || req.Item.Kind() == core.KindPlaylist {
		return core.ErrUnauthorized
	}
	return nil
}

func (a Source) ownerUploadStamp(data []byte) string {
	return "owner:" + strconv.FormatInt(a.now().Unix(), 10) + ":" + artworkDigest(data)
}

func requestContentType(r *http.Request) (string, bool) {
	vals := r.Header.Values("Content-Type")
	if len(vals) == 0 {
		return "", true
	}
	if len(vals) > 1 {
		return "", false
	}
	raw := strings.TrimSpace(vals[0])
	if raw == "" {
		return "", true
	}
	ct, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return "", false
	}
	if ct == "application/octet-stream" || ct == "binary/octet-stream" {
		return "", true
	}
	return ct, true
}

// UploadRequest shares bounded decoding and URL fetching between adapters.
func (a Source) UploadRequest(w http.ResponseWriter, r *http.Request, req frontend.ArtworkRequest, kind string, encoded bool) error {
	if err := a.checkArtworkUploader(req, kind); err != nil {
		return err
	}
	if req.Item.Kind() == core.KindPlaylist {
		if err := a.checkPlaylistPosterAccess(r.Context(), req); err != nil {
			return err
		}
	}
	var data []byte
	var ct string
	var err error
	if u := r.URL.Query().Get("url"); u != "" {
		if a.URLImages == nil {
			return core.ErrNotAvailable
		}
		data, ct, err = a.URLImages.GetUntrustedURL(r.Context(), u)
	} else {
		mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if !encoded && mediaType == "multipart/form-data" {
			r.Body = http.MaxBytesReader(w, r.Body, MaxImageBytes+65536)
			parts, err := r.MultipartReader()
			if err != nil {
				return err
			}
			for {
				part, err := parts.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					return err
				}
				if part.FileName() == "" {
					continue
				}
				if data != nil {
					return core.ErrUnsupported
				}
				data, err = io.ReadAll(io.LimitReader(part, MaxImageBytes+1))
				if err != nil {
					return err
				}
				if len(data) > MaxImageBytes {
					return core.ErrNotAvailable
				}
			}
			return a.Upload(r.Context(), req, kind, data, http.DetectContentType(data))
		}
		var ok bool
		ct, ok = requestContentType(r)
		if !ok {
			return core.ErrNotAvailable
		}
		var body io.Reader = http.MaxBytesReader(w, r.Body, MaxImageBytes*2)
		if encoded {
			body = base64.NewDecoder(base64.StdEncoding, body)
		}
		data, err = io.ReadAll(io.LimitReader(body, MaxImageBytes+1))
		if err == nil && !encoded && ct == "" {
			ct = http.DetectContentType(data)
		}
	}
	if err != nil {
		return err
	}
	return a.Upload(r.Context(), req, kind, data, ct)
}

func (a Source) OwnerArtwork(ctx context.Context, req frontend.ArtworkRequest, kind string) ([]byte, string, error) {
	if req.Viewer == nil {
		return nil, "", core.ErrNotFound
	}
	if req.Item.Kind() == core.KindPlaylist {
		if kind != frontend.ImagePoster {
			return nil, "", core.ErrNotFound
		}
		return a.ReadPlaylistPoster(ctx, req, "")
	}
	if artworkCollectionKey(req.Item) {
		collection, err := a.collection(ctx, req)
		if err != nil {
			return nil, "", err
		}
		return a.ReadTitleOwnerArtwork(ctx, &core.Title{Key: req.Item, Title: collection.Title}, kind)
	}
	var t *core.Title
	var err error
	personal := a.isPersonalKey(req.Item)
	if req.Item.IsPluginKey() {
		if a.PluginItem == nil {
			return nil, "", core.ErrNotFound
		}
		t, _, err = a.PluginItem(ctx, req.Viewer, req.Device, req.Item)
	} else if personal {
		t, err = a.PersonalItem(ctx, req.Viewer, req.Device, req.Item)
	} else {
		t, err = a.title(ctx, req.Item)
		if t != nil && !a.visible(ctx, req.Viewer, t) {
			return nil, "", core.ErrNotFound
		}
	}
	if err != nil || t == nil || t.Key != req.Item || (!personal && !t.IsReleased(a.now()) && !frontend.LocalMovieArtworkAllowed(ctx, req.Viewer, req.Item) &&
		!a.undatedOwnerSeason(ctx, t)) {
		return nil, "", core.ErrNotFound
	}
	return a.ReadTitleOwnerArtwork(ctx, t, kind)
}

// ReadTitleOwnerArtwork reads owner art for a title the caller has authorized.
func (a Source) ReadTitleOwnerArtwork(ctx context.Context, t *core.Title, kind string) ([]byte, string, error) {
	if !manualArtworkKind(kind) || t == nil {
		return nil, "", core.ErrNotFound
	}
	ctx = frontend.WithArtworkTitle(ctx, t)
	if (t.ManualArtwork != 0 || artworkCollectionKey(t.Key)) && a.ManualArtworkDB != nil && (a.OwnerEnabled == nil || a.OwnerEnabled()) {
		var data []byte
		var ct string
		err := a.ManualArtworkDB.QueryRowContext(ctx, `SELECT data,content_type FROM catalog_manual_artwork WHERE key=? AND kind=?`, ownerStorageKey(t.Key), kind).Scan(&data, &ct)
		if err == nil {
			return data, ct, nil
		}
	}
	return a.readOwnerPath(t.Key, kind, a.selectedOwnerPath(ctx, t.Key, kind))
}

func (a Source) readOwnerPath(key core.RatingKey, kind, p string) ([]byte, string, error) {
	if p == "" {
		return nil, "", core.ErrNotFound
	}
	var f *os.File
	var err error
	if p != a.ownerPath(key, kind) && a.AssetFolder != nil {
		folder := a.AssetFolder()
		root, e := os.OpenRoot(folder)
		if e != nil {
			return nil, "", e
		}
		defer root.Close()
		relative, e := filepath.Rel(folder, p)
		if e != nil {
			return nil, "", e
		}
		f, err = encguard.KeepOpen(root.Open(relative))
	} else {
		f, err = encguard.KeepOpen(os.Open(p))
	}
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxImageBytes+1))
	if err != nil || len(data) > MaxImageBytes {
		return nil, "", core.ErrNotAvailable
	}
	ct := http.DetectContentType(data)
	cfg, _, e := image.DecodeConfig(bytes.NewReader(data))
	if e != nil || cfg.Width < 1 || cfg.Height < 1 || int64(cfg.Width)*int64(cfg.Height) > 40000000 || (ct != "image/jpeg" && ct != "image/png" && ct != "image/webp") {
		return nil, "", core.ErrNotAvailable
	}
	return data, ct, nil
}

func (a Source) selectedOwnerPath(ctx context.Context, key core.RatingKey, kind string) string {
	if a.OwnerEnabled != nil && !a.OwnerEnabled() {
		return ""
	}
	p := a.ownerPath(key, kind)
	if p != "" && ownerFolder(a.OwnerDir).mayExist(a.OwnerDir, filepath.Base(p)) {
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p
		}
	}
	if a.Assets == nil || a.AssetFolder == nil || !manualArtworkKind(kind) {
		return ""
	}
	folder := a.AssetFolder()
	if folder == "" {
		return ""
	}
	if c, ok := frontend.ArtworkCollection(ctx, key); ok {
		return a.Assets.PathFor(ctx, folder, &core.Title{Key: c.Key, Title: c.Title}, nil, kind)
	}
	if !key.IsTitleKey() && key.Kind() != core.KindSeason && key.Kind() != core.KindEpisode && !artworkCollectionKey(key) {
		return ""
	}
	t, err := a.title(ctx, key)
	if err != nil || t == nil {
		return ""
	}
	var parent *core.Title
	if t.Type == core.TypeSeason || t.Type == core.TypeEpisode {
		showKey := t.ShowKey
		if showKey == 0 {
			showKey = t.Key.Parent()
			if t.Type == core.TypeEpisode {
				showKey = showKey.Parent()
			}
		}
		if showKey != 0 {
			parent, _ = a.title(ctx, showKey)
		}
	}
	return a.Assets.PathFor(ctx, folder, t, parent, kind)
}

// OwnerArtworkVersion uses file metadata, never reading image bytes on a list.
func (a Source) OwnerArtworkVersion(t *core.Title, kind string) string {
	return a.OwnerArtworkVersionContext(context.Background(), t, kind)
}

func (a Source) OwnerArtworkVersionContext(ctx context.Context, t *core.Title, kind string) string {
	if t == nil {
		return ""
	}
	ctx = frontend.WithArtworkTitle(ctx, t)
	stamp := ""
	if t.ManualArtwork&artworkBit(kind) != 0 {
		stamp = a.manualArtworkRevision(ctx, t.Key, kind).renderVersion()
	}
	if stamp == "" {
		_, stamp = a.ownerImage(ctx, t.Key, kind)
	}
	return opaqueOwnerArtworkVersion(stamp)
}

func opaqueOwnerArtworkVersion(stamp string) string {
	if stamp == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(stamp))
	return fmt.Sprintf("%x", sum[:16])
}

// OwnerStatus only runs when an owner opens the integration. Work is bounded;
// it never walks the catalog or reads image bytes.
func (a Source) OwnerStatus() (count int, last time.Time, limited bool, err error) {
	count, last, limited, err = a.OwnerLocalStatus()
	if err != nil {
		return
	}
	if a.ManualArtworkDB != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		rows, queryErr := a.ManualArtworkDB.QueryContext(ctx, `SELECT stamp FROM catalog_manual_artwork
			WHERE kind='poster' AND stamp LIKE 'owner:%' LIMIT 10001`)
		if queryErr != nil {
			return 0, time.Time{}, false, queryErr
		}
		for rows.Next() {
			var stamp string
			if err := rows.Scan(&stamp); err != nil {
				rows.Close()
				return count, last, limited, err
			}
			count++
			sec, _, _ := strings.Cut(strings.TrimPrefix(stamp, "owner:"), ":")
			if seconds, err := strconv.ParseInt(sec, 10, 64); err == nil && seconds > last.Unix() {
				last = time.Unix(seconds, 0)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return count, last, limited, err
		}
		limited = limited || count > 10000
	}
	return
}

func (a Source) OwnerLocalStatus() (count int, last time.Time, limited bool, err error) {
	if a.OwnerDir == "" {
		return
	}
	f, err := os.Open(a.OwnerDir)
	if os.IsNotExist(err) {
		return 0, time.Time{}, false, nil
	}
	if err != nil {
		return
	}
	defer f.Close()
	entries, err := f.ReadDir(10001)
	if err == io.EOF {
		err = nil
	}
	limited = limited || len(entries) > 10000
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), "-"+frontend.ImagePoster) {
			continue
		}
		info, e := entry.Info()
		if e != nil {
			return count, last, limited, e
		}
		count++
		if info.ModTime().After(last) {
			last = info.ModTime()
		}
	}
	return
}

// ClearOwner removes uploaded posters and backgrounds in bounded batches.
func (a Source) ClearOwner() (bool, error) {
	if a.ManualArtworkDB != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		more, err := a.clearSharedOwnerUploads(ctx)
		if more || err != nil {
			return more, err
		}
	}
	if a.OwnerDir == "" {
		return false, nil
	}
	f, err := os.Open(a.OwnerDir)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	entries, err := f.ReadDir(256)
	if err != nil && err != io.EOF {
		return false, err
	}
	removed := 0
	for _, entry := range entries {
		if !entry.Type().IsRegular() || (!strings.HasSuffix(entry.Name(), "-"+frontend.ImagePoster) && !strings.HasSuffix(entry.Name(), "-"+frontend.ImageBackdrop)) {
			continue
		}
		if err := os.Remove(filepath.Join(a.OwnerDir, entry.Name())); err != nil && !os.IsNotExist(err) {
			return false, err
		}
		ownerFolder(a.OwnerDir).remove(entry.Name())
		removed++
	}
	return len(entries) == 256 && removed > 0, nil
}

func manualArtworkKind(kind string) bool {
	return kind == frontend.ImagePoster || kind == frontend.ImageBackdrop || kind == frontend.ImageLogo || kind == frontend.ImageStill
}

type manualArtworkPageKey struct{}

type ownerArtworkRevision struct {
	stamp  string
	titled bool
	skip   bool
}

func (r ownerArtworkRevision) renderVersion() string {
	if r.titled && r.skip {
		return r.stamp + "\x00skip-title-layers"
	}
	return r.stamp
}

func (a Source) ownerArtworkRevisions() string {
	titled := `COALESCE(json_extract(asset.payload,'$.Source.art.language'),'')<>'xx'`
	skip := `json_extract(app.payload,'$.SkipTitleOverlays')=1`
	if store.DialectOf(a.ManualArtworkDB) == store.Postgres {
		titled = `COALESCE(CAST(asset.payload AS JSON)->'Source'->'art'->>'language','')<>'xx'`
		skip = `CAST(app.payload AS JSON)->>'SkipTitleOverlays'='true'`
	}
	return `SELECT current.key,current.kind,current.stamp,
		CASE WHEN asset.asset IS NOT NULL AND ` + titled + ` THEN 1 ELSE 0 END,
		CASE WHEN ` + skip + ` THEN 1 ELSE 0 END
		FROM catalog_manual_artwork current
		LEFT JOIN artwork_mediux_asset asset ON current.stamp LIKE 'mediux:%' AND
			asset.target=current.key AND asset.kind=current.kind AND asset.applied=current.stamp AND asset.reverted=0
		LEFT JOIN artwork_mediux_application app ON app.id=asset.application`
}

func (a Source) WithOwnerCollectionArtworkPage(ctx context.Context, keys []core.RatingKey) context.Context {
	return a.withOwnerArtworkKeys(ctx, keys)
}

func (a Source) WithOwnerArtworkPage(ctx context.Context, titles []core.Title) context.Context {
	keys := make([]core.RatingKey, 0, len(titles))
	for _, title := range titles {
		if title.ManualArtwork != 0 {
			keys = append(keys, title.Key)
		}
	}
	return a.withOwnerArtworkKeys(ctx, keys)
}

func (a Source) withOwnerArtworkKeys(ctx context.Context, keys []core.RatingKey) context.Context {
	if a.ManualArtworkDB == nil || a.OwnerEnabled != nil && !a.OwnerEnabled() {
		return ctx
	}
	stamps := make(map[core.RatingKey]map[string]ownerArtworkRevision)
	for _, key := range keys {
		stamps[ownerStorageKey(key)] = make(map[string]ownerArtworkRevision)
	}
	if len(stamps) == 0 {
		return ctx
	}
	normalized := make([]core.RatingKey, 0, len(stamps))
	for key := range stamps {
		normalized = append(normalized, key)
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return ctx
	}
	base := a.ownerArtworkRevisions()
	query := base + ` WHERE current.key IN (SELECT value FROM json_each(?))`
	if store.DialectOf(a.ManualArtworkDB) == store.Postgres {
		query = base + ` WHERE current.key IN (SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON)))`
	}
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, a.ManualArtworkDB), query, string(encoded))
	if err != nil {
		return ctx
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var kind, stamp string
		var titled, skip int
		if err := rows.Scan(&key, &kind, &stamp, &titled, &skip); err != nil {
			return ctx
		}
		stamps[key][kind] = ownerArtworkRevision{stamp, titled != 0, skip != 0}
	}
	if rows.Err() != nil {
		return ctx
	}
	return context.WithValue(ctx, manualArtworkPageKey{}, stamps)
}

func (a Source) manualArtworkStamp(ctx context.Context, key core.RatingKey, kind string) string {
	return a.manualArtworkRevision(ctx, key, kind).stamp
}

func (a Source) manualArtworkRevision(ctx context.Context, key core.RatingKey, kind string) ownerArtworkRevision {
	if a.ManualArtworkDB == nil || !manualArtworkKind(kind) || a.OwnerEnabled != nil && !a.OwnerEnabled() {
		return ownerArtworkRevision{}
	}
	key = ownerStorageKey(key)
	page, _ := ctx.Value(manualArtworkPageKey{}).(map[core.RatingKey]map[string]ownerArtworkRevision)
	if stamps, ok := page[key]; ok {
		return stamps[kind]
	}
	var stamp string
	var titled, skip int
	_ = a.ManualArtworkDB.QueryRowContext(ctx, a.ownerArtworkRevisions()+` WHERE current.key=? AND current.kind=?`,
		key, kind).Scan(&key, &kind, &stamp, &titled, &skip)
	return ownerArtworkRevision{stamp, titled != 0, skip != 0}
}

func (a Source) UploadManualArtwork(w http.ResponseWriter, r *http.Request, viewer *core.Viewer, key core.RatingKey, kind string) error {
	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); r.URL.Query().Get("url") == "" && mediaType != "multipart/form-data" {
		// The console posts a bounded binary body and lets the image service
		// identify and validate the actual file format.
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxImageBytes))
		if err != nil {
			return core.ErrUnsupported
		}
		return a.upload(r.Context(), frontend.ArtworkRequest{Item: key, Viewer: viewer}, kind, data, http.DetectContentType(data), r.URL.Query().Get("initial") == "1")
	}
	return a.UploadRequest(w, r, frontend.ArtworkRequest{Item: key, Viewer: viewer}, kind, false)
}
