package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/encguard"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
)

var (
	personalPosterInFlight        sync.Map
	personalPosterPlaceholderOnce sync.Once
	personalPosterPlaceholderData []byte
)

func personalPosterPlaceholderJPEG() []byte {
	personalPosterPlaceholderOnce.Do(func() {
		img := image.NewRGBA(image.Rect(0, 0, 320, 180))
		draw.Draw(img, img.Bounds(), &image.Uniform{C: color.RGBA{R: 28, G: 33, B: 43, A: 255}}, image.Point{}, draw.Src)
		inner := image.Rect(16, 16, 304, 164)
		draw.Draw(img, inner, &image.Uniform{C: color.RGBA{R: 36, G: 42, B: 54, A: 255}}, image.Point{}, draw.Src)
		var buf bytes.Buffer
		_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80})
		personalPosterPlaceholderData = buf.Bytes()
	})
	return personalPosterPlaceholderData
}

func (a *App) isPersonalLocalKey(key core.RatingKey) bool {
	return a != nil && a.spikeLibrary == nil && key.IsLocalPersonalKey()
}

func (a *App) isKindPlaybackKey(key core.RatingKey) bool {
	return key.IsPluginKey() || (a != nil && a.spikeLibrary == nil && key.IsLocalFileKey())
}

func personalFolderTitle(folder localmedia.PersonalFolder) core.Title {
	t := core.Title{
		Key:        core.LocalFolderKey(folder.ID),
		Type:       core.TypeShow,
		KindLevel:  "folder",
		LibraryID:  folder.LibraryID,
		MBItemType: "Folder",
		MediaClass: core.MediaClassVideo,
		MediaRole:  core.MediaRoleCollection,
		Title:      folder.Name,
		SortTitle:  strings.ToLower(folder.Name),
		ChildCount: folder.ChildCount,
	}
	if folder.ParentID > 0 {
		t.ParentKey = core.LocalFolderKey(folder.ParentID)
		if folder.ParentPath != "" {
			t.ParentTitle = path.Base(folder.ParentPath)
		}
	}
	return t
}

func personalPosterRevision(version scan.FileVersion) string {
	key := version.Key
	if key.IsZero() {
		key = scan.FileKey{}
	}
	digest := sha256.Sum256(fmt.Appendf(nil, "%d/%d/%d/%d", version.Size, version.ModTime.UnixNano(), key.Volume, key.Index))
	return fmt.Sprintf("%x", digest[:12])
}

func personalItemTitle(item localmedia.PersonalItem) core.Title {
	stamp := fmt.Sprintf("%s%d/%s", frontend.PersonalPosterPrefix, item.FileID, personalPosterRevision(item.ArtworkVersion()))
	t := core.Title{
		Key:        core.LocalKey(item.FileID),
		Type:       core.TypeMovie,
		KindLevel:  "video",
		LibraryID:  item.LibraryID,
		MBItemType: "Video",
		MediaClass: core.MediaClassVideo,
		MediaRole:  core.MediaRoleItem,
		Title:      item.Title,
		SortTitle:  strings.ToLower(item.Title),
		Runtime:    item.Duration,
		AddedAt:    item.ModTime,
		PosterPath: stamp,
	}
	if !item.ModTime.IsZero() {
		t.PluginAddedAt = item.ModTime.Unix()
	}
	if item.ParentFolderID > 0 {
		t.ParentKey = core.LocalFolderKey(item.ParentFolderID)
		if item.ParentPath != "" {
			t.ParentTitle = path.Base(item.ParentPath)
		}
	}
	return t
}

func (a *App) personalStoredTitle(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if !a.isPersonalLocalKey(key) {
		return nil, core.ErrNotFound
	}
	svc := a.localMediaService()
	if svc == nil {
		return nil, core.ErrNotFound
	}
	if folderID, ok := key.LocalFolderID(); ok {
		folder, err := svc.GetPersonalFolder(ctx, folderID)
		if err != nil {
			if errors.Is(err, localmedia.ErrNotFound) {
				return nil, core.ErrNotFound
			}
			return nil, err
		}
		t := personalFolderTitle(folder)
		return &t, nil
	}
	if fileID, ok := key.LocalFileID(); ok {
		item, _, err := svc.GetPersonalItem(ctx, fileID)
		if err != nil {
			if errors.Is(err, localmedia.ErrNotFound) {
				return nil, core.ErrNotFound
			}
			return nil, err
		}
		t := personalItemTitle(item)
		return &t, nil
	}
	return nil, core.ErrNotFound
}

func (a *App) authorizePersonalLibrary(ctx context.Context, viewer *core.User, libID core.LibraryID, requirePublished, retained bool) (*core.User, core.Library, error) {
	if a == nil || viewer == nil || viewer.ID <= 0 || libID <= 0 {
		return nil, core.Library{}, core.ErrUnauthorized
	}
	active := viewer
	if a.users != nil {
		resolved, err := a.users.PolicyUser(ctx, viewer.ID)
		if err != nil || resolved == nil || resolved.ID != viewer.ID {
			return nil, core.Library{}, core.ErrUnauthorized
		}
		active = resolved
	}
	if a.libraries == nil {
		return nil, core.Library{}, core.ErrNotFound
	}
	lib, err := a.libraries.Get(ctx, libID)
	if errors.Is(err, core.ErrNotFound) && retained {
		libs, lerr := a.libraries.ListRetained(ctx)
		if lerr != nil {
			return nil, core.Library{}, lerr
		}
		found := false
		for _, candidate := range libs {
			if candidate.ID == libID {
				lib = candidate
				found = true
				break
			}
		}
		if !found {
			return nil, core.Library{}, core.ErrNotFound
		}
	} else if err != nil {
		return nil, core.Library{}, err
	}
	if lib.Hidden || !lib.HasFolderSources() {
		return nil, core.Library{}, core.ErrNotFound
	}
	if !experience.SectionAllowed(active, int(lib.ID)) {
		return nil, core.Library{}, core.ErrNotFound
	}
	app := core.LiveApp(ctx)
	if app != "" {
		if _, _, ok := presentLibraryForProtocol(lib.Present, core.Protocol(app), lib.MediaType); !ok {
			return nil, core.Library{}, core.ErrNotFound
		}
	} else if requirePublished {
		published := false
		for protocol := range libraryPresentations {
			if _, _, ok := presentLibraryForProtocol(lib.Present, protocol, lib.MediaType); ok {
				published = true
				break
			}
		}
		if !published {
			return nil, core.Library{}, core.ErrNotFound
		}
	}
	return active, lib, nil
}

func (a *App) sharedPersonalArtworkItem(ctx context.Context, viewer *core.User, _ core.Device, key core.RatingKey) (*core.Title, error) {
	if a == nil || viewer == nil || !a.isPersonalLocalKey(key) {
		return nil, core.ErrUnauthorized
	}
	svc := a.localMediaService()
	if svc == nil {
		return nil, core.ErrNotFound
	}
	active := viewer
	if a.users != nil {
		resolved, err := a.users.PolicyUser(ctx, viewer.ID)
		if err != nil || resolved == nil || resolved.ID != viewer.ID {
			return nil, core.ErrUnauthorized
		}
		active = resolved
	}
	vctx := core.WithCatalogViewer(ctx, active)
	var title core.Title
	if folderID, ok := key.LocalFolderID(); ok {
		folder, err := svc.GetPersonalFolder(vctx, folderID)
		if err != nil {
			if errors.Is(err, localmedia.ErrNotFound) {
				return nil, core.ErrNotFound
			}
			return nil, err
		}
		title = personalFolderTitle(folder)
	} else if fileID, ok := key.LocalFileID(); ok {
		item, _, err := svc.GetPersonalItem(vctx, fileID)
		if err != nil {
			if errors.Is(err, localmedia.ErrNotFound) {
				return nil, core.ErrNotFound
			}
			return nil, err
		}
		title = personalItemTitle(item)
	} else {
		return nil, core.ErrNotFound
	}
	if _, _, err := a.authorizePersonalLibrary(ctx, active, title.LibraryID, false, false); err != nil {
		return nil, err
	}
	if !experience.TitleAllowedContext(ctx, a.safety, active, &title) {
		return nil, core.ErrNotFound
	}
	return &title, nil
}

func (a *App) personalPlayableTitle(ctx context.Context, viewer *core.Viewer, key core.RatingKey, retained bool) (*core.Title, localmedia.PersonalItem, localmedia.File, error) {
	fileID, ok := key.LocalFileID()
	if !ok || !a.isPersonalLocalKey(key) || viewer == nil || viewer.ID <= 0 {
		return nil, localmedia.PersonalItem{}, localmedia.File{}, core.ErrNotFound
	}
	svc := a.localMediaService()
	if svc == nil {
		return nil, localmedia.PersonalItem{}, localmedia.File{}, core.ErrNotFound
	}
	active := viewer
	if a.users != nil {
		resolved, err := a.users.PolicyUser(ctx, viewer.ID)
		if err != nil || resolved == nil || resolved.ID != viewer.ID {
			return nil, localmedia.PersonalItem{}, localmedia.File{}, core.ErrNotFound
		}
		active = resolved
	}
	item, file, err := svc.GetPersonalItem(core.WithCatalogViewer(ctx, active), fileID)
	if err != nil {
		return nil, localmedia.PersonalItem{}, localmedia.File{}, core.ErrNotFound
	}
	if _, _, err := a.authorizePersonalLibrary(ctx, active, item.LibraryID, true, retained); err != nil {
		return nil, localmedia.PersonalItem{}, localmedia.File{}, core.ErrNotFound
	}
	title := personalItemTitle(item)
	if !experience.TitleAllowedContext(ctx, a.safety, active, &title) {
		return nil, localmedia.PersonalItem{}, localmedia.File{}, core.ErrNotFound
	}
	return &title, item, file, nil
}

func (a *App) readPersonalPoster(ctx context.Context, viewer *core.User, fileID int64) ([]byte, string, error) {
	if a == nil || viewer == nil || fileID <= 0 || a.spikeLibrary != nil {
		return nil, "", core.ErrUnauthorized
	}
	svc := a.localMediaService()
	if svc == nil {
		return nil, "", core.ErrNotFound
	}
	active := viewer
	if a.users != nil {
		resolved, err := a.users.PolicyUser(ctx, viewer.ID)
		if err != nil || resolved == nil || resolved.ID != viewer.ID {
			return nil, "", core.ErrUnauthorized
		}
		active = resolved
	}
	item, _, err := svc.GetPersonalItem(core.WithCatalogViewer(ctx, active), fileID)
	if err != nil {
		if errors.Is(err, localmedia.ErrNotFound) {
			return nil, "", core.ErrNotFound
		}
		return nil, "", err
	}
	if _, _, err := a.authorizePersonalLibrary(ctx, active, item.LibraryID, false, false); err != nil {
		return nil, "", err
	}
	title := personalItemTitle(item)
	if !experience.TitleAllowedContext(ctx, a.safety, active, &title) {
		return nil, "", core.ErrNotFound
	}

	var cacheDir, cachePath string
	if a.opts.DataDir != "" {
		cacheDir = filepath.Join(a.localCacheRoot(), "personal-posters")
		cachePath = filepath.Join(cacheDir, fmt.Sprintf("%d-%s.jpg", item.FileID, personalPosterRevision(item.ArtworkVersion())))
		if data, err := artwork.ReadCachedJPEG(cachePath); err == nil && len(data) > 0 {
			return data, "image/jpeg", nil
		}
	}

	// MetadataQueue / folder listing passes CachedArtworkOnly: never trigger
	// frame extraction and never cache hashes of the temporary placeholder.
	if artwork.IsCachedArtworkOnly(ctx) {
		return nil, "", core.ErrNotAvailable
	}

	kitimages.MarkNoStore(ctx)
	if cachePath != "" {
		a.kickPersonalPosterExtract(active, item, cacheDir, cachePath)
	}
	return personalPosterPlaceholderJPEG(), "image/jpeg", nil
}

func (a *App) kickPersonalPosterExtract(viewer *core.User, item localmedia.PersonalItem, cacheDir, cachePath string) {
	if _, loaded := personalPosterInFlight.LoadOrStore(cachePath, struct{}{}); loaded {
		return
	}
	viewerCopy := *viewer
	if !a.background.Start(func(bgCtx context.Context) {
		defer personalPosterInFlight.Delete(cachePath)
		a.extractPersonalPoster(bgCtx, &viewerCopy, item, cacheDir, cachePath)
	}) {
		personalPosterInFlight.Delete(cachePath)
	}
}

func (a *App) personalPosterFFmpegPath() string {
	if a.transcoder != nil {
		if p := strings.TrimSpace(a.transcoder.FFmpegPath()); p != "" {
			return p
		}
	}
	if a.cfg != nil {
		if p := strings.TrimSpace(a.cfg.Read().Transcode.FFmpegPath); p != "" {
			return p
		}
	}
	p, _ := exec.LookPath("ffmpeg")
	return p
}

func (a *App) extractPersonalPoster(ctx context.Context, viewer *core.User, item localmedia.PersonalItem, cacheDir, cachePath string) {
	if st, err := os.Stat(cachePath); err == nil && st.Size() > 0 {
		return
	}
	ffmpegPath := a.personalPosterFFmpegPath()
	if ffmpegPath == "" {
		return
	}
	svc := a.localMediaService()
	if svc == nil {
		return
	}
	vctx := core.WithCatalogViewer(ctx, viewer)
	f, err := svc.OpenFile(vctx, item.FileID)
	if err != nil {
		return
	}
	_ = f.Close()
	fullPath, root, file, err := svc.AbsolutePath(vctx, item.FileID)
	if err != nil || file.MatchState != localmedia.StatePersonal || file.Unreadable || personalPosterRevision(file.IdentityVersion()) != personalPosterRevision(item.ArtworkVersion()) {
		return
	}
	observed, err := scan.ObserveFileVersion(fullPath)
	if err != nil || item.Version.Changed(observed) {
		return
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(cacheDir, ".poster-*.jpg")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer func() { _ = os.Remove(tmpPath) }()

	seek := time.Duration(0)
	if item.Duration > 0 {
		seek = min(item.Duration/10, 5*time.Second)
	}
	if !runPersonalPosterFFmpeg(ctx, ffmpegPath, fullPath, tmpPath, seek) && seek > 0 {
		if !runPersonalPosterFFmpeg(ctx, ffmpegPath, fullPath, tmpPath, 0) {
			return
		}
	} else if st, err := os.Stat(tmpPath); err != nil || st.Size() == 0 {
		return
	}
	currentPath, currentRoot, current, err := svc.AbsolutePath(vctx, item.FileID)
	if err != nil || currentPath != fullPath || currentRoot.ID != root.ID || currentRoot.DeviceID != root.DeviceID ||
		current.MatchState != localmedia.StatePersonal || current.Unreadable ||
		personalPosterRevision(current.IdentityVersion()) != personalPosterRevision(item.ArtworkVersion()) {
		return
	}
	after, err := scan.ObserveFileVersion(currentPath)
	if err != nil || observed.Changed(after) {
		return
	}
	_ = artwork.PublishCachedJPEG(tmpPath, cachePath)
}

func runPersonalPosterFFmpeg(ctx context.Context, ffmpegPath, inputPath, outputPath string, seek time.Duration) bool {
	runCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	seekSec := strconv.FormatFloat(seek.Seconds(), 'f', 3, 64)
	cmd := encguard.Guard(exec.CommandContext(
		runCtx,
		ffmpegPath,
		"-nostdin",
		"-hide_banner",
		"-loglevel", "error",
		"-y",
		"-ss", seekSec,
		"-i", inputPath,
		"-frames:v", "1",
		"-vf", "scale='min(640,iw)':-2",
		"-q:v", "4",
		"-f", "image2",
		outputPath,
	))
	if err := cmd.Run(); err != nil {
		return false
	}
	st, err := os.Stat(outputPath)
	return err == nil && st.Size() > 0
}
