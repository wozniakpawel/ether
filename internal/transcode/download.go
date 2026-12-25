package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Offline downloads: a resolved source is copied, or converted when a
// copy cannot produce an MP4 the requesting client's download profile
// plays, into a standalone faststart MP4 under the transcode temp dir.
// faststart moves the moov atom to the front, which needs a seekable
// output, so downloads cannot be a pure pipe: the file lands in a temp
// first and is then served with Range + exact Content-Length (which is
// also what lets clients resume). Files are bounded by a disk budget
// and deleted on release, expiry or startup — never permanent storage.
// Converting downloads reuse the streaming hardware pipeline and take
// one encode slot per viewer (in addition to the remuxer's global cap).

// mp4CopyVideo / mp4CopyAudio are the codecs that copy into an MP4 every
// current mobile Plex client plays. Anything else (AV1, VP9, TrueHD,
// DTS) is converted to the profile's H.264/HEVC + AAC/AC3 target.
// Image subtitles are burned when the request asks, otherwise dropped.
var (
	mp4CopyVideo = map[string]bool{"h264": true, "hevc": true}
	mp4CopyAudio = map[string]bool{"aac": true, "ac3": true, "eac3": true, "mp3": true, "alac": true}
)

// DownloadCopyable reports whether info's video (and chosen audio) can be
// stream-copied to MP4, returning the streams a remux would keep.
func DownloadCopyable(info core.MediaInfo, audioStream int, caps core.ClientCaps) (video, audio *core.StreamInfo, ok bool) {
	v := info.Video()
	if v == nil || !mp4CopyVideo[strings.ToLower(v.Codec)] {
		return nil, nil, false
	}
	if len(caps.VideoCodecs) > 0 && !caps.SupportsVideo(strings.ToLower(v.Codec)) {
		return nil, nil, false
	}
	a := pickAudio(info, audioStream)
	if a != nil {
		ac := strings.ToLower(a.Codec)
		if !mp4CopyAudio[ac] {
			return nil, nil, false
		}
		if len(caps.AudioCodecs) > 0 && !caps.SupportsAudio(ac) {
			return nil, nil, false
		}
	}
	return v, a, true
}

// DownloadRemuxer remuxes resolved sources to temporary MP4s. It
// implements core.DownloadRemuxer.
type DownloadRemuxer struct {
	m      *Manager
	dir    string
	budget int64
	sem    chan struct{}

	mu          sync.Mutex
	used        int64
	files       map[string]downloadFile
	viewerEnc   map[int64]chan struct{}
	viewerLimit int
}

type downloadFile struct {
	bytes         int64
	adoptedAt     time.Time
	removePending bool
}

var _ core.DownloadRemuxer = (*DownloadRemuxer)(nil)

// NewDownloadRemuxer prepares the download temp dir under the transcode
// temp dir. Boot cleanup follows the single stale-download policy (see
// staleDownloadAge in manager.go for who deletes what): stale dl-*
// orphans are removed by cleanStaleDownloads, while fresh dl-* orphans
// it keeps are ADOPTED by the new remuxer — registered in files/used at
// their real size, with their real mtime, so they count against the
// disk budget from the start and expire at runtime via
// expireStaleAdopted once they cross staleDownloadAge.
func (m *Manager) NewDownloadRemuxer(cfg config.Downloads) (*DownloadRemuxer, error) {
	dir := filepath.Join(m.tempDir, "downloads")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("transcode: download dir: %w", err)
	}
	cleanStaleDownloads(dir)
	budget := cfg.DiskBudgetBytes
	if budget <= 0 {
		budget = 20 << 30
	}
	n := cfg.MaxConcurrent
	if n <= 0 {
		n = 2
	}
	d := &DownloadRemuxer{
		m: m, dir: dir, budget: budget,
		sem:         make(chan struct{}, n),
		files:       map[string]downloadFile{},
		viewerEnc:   map[int64]chan struct{}{},
		viewerLimit: max(1, cfg.MaxConcurrentPerUser),
	}
	d.adoptOrphans()
	return d, nil
}

// isRemuxDownloadFile reports whether name is one of the only files
// RemuxDownload creates in the downloads dir: the finished
// dl-<hex>.mp4 (see RemuxDownload) and the dl-<hex>.mp4.part partial it
// renames into place. It is the predicate of the single stale-download
// policy (cleanStaleDownloads) and of orphan adoption (adoptOrphans).
func isRemuxDownloadFile(name string) bool {
	if !strings.HasPrefix(name, "dl-") {
		return false
	}
	name = strings.TrimSuffix(name, ".part")
	return len(name) > len("dl-") && strings.HasSuffix(name, ".mp4")
}

// adoptOrphans registers fresh dl-* files left by a previous process in
// files/used at their real size, with their real mtime in adopted.
// cleanStaleDownloads has already removed the stale ones, so everything
// matching isRemuxDownloadFile here is fresh and retained — but retained
// must not mean invisible: without adoption a retained orphan would sit
// on disk outside the budget (UsedBytes would report 0 for it and
// admission would hand its bytes out again). Adopted files expire at
// runtime in expireStaleAdopted; unrelated files are never adopted.
func (d *DownloadRemuxer) adoptOrphans() {
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !isRemuxDownloadFile(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		path := filepath.Join(d.dir, e.Name())
		d.files[path] = downloadFile{bytes: info.Size(), adoptedAt: info.ModTime()}
		d.used += info.Size()
	}
}

// expireStaleAdopted removes adopted orphans whose real mtime has
// crossed staleDownloadAge, freeing their budget. It is the runtime
// counterpart of cleanStaleDownloads (boot): same predicate, same age.
// Only adopted files are eligible — a file this process remuxed may be
// held for a caller far longer than staleDownloadAge and is freed only
// by ReleaseDownload. Called on the admission path (RemuxDownload), so
// stale adopted bytes are reclaimed before new budget is handed out.
func (d *DownloadRemuxer) expireStaleAdopted(now time.Time) {
	cutoff := now.Add(-staleDownloadAge)
	d.mu.Lock()
	defer d.mu.Unlock()
	for path, file := range d.files {
		if file.removePending {
			d.removeDownloadLocked(path, file)
			continue
		}
		if file.adoptedAt.IsZero() || !file.adoptedAt.Before(cutoff) || retainedDownload(path, now) {
			continue
		}
		// A partial file left by an active process can still be growing.
		if info, err := os.Stat(path); err == nil {
			d.used += info.Size() - file.bytes
			file.bytes, file.adoptedAt = info.Size(), info.ModTime()
			d.files[path] = file
			if !file.adoptedAt.Before(cutoff) {
				continue
			}
		} else if !os.IsNotExist(err) {
			continue
		}
		d.removeDownloadLocked(path, file)
	}
}

// downloadArgs builds the ffmpeg argument list for a copy remux.
func downloadArgs(input string, video, audio *core.StreamInfo, out string) []string {
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "warning", "-nostats",
		"-progress", "pipe:1", "-y"}
	args = append(args, inputSafetyArgs(input, false)...)
	args = append(args, httpInputArgs(input, true)...)
	args = append(args, "-i", input, "-map", fmt.Sprintf("0:%d", video.Index))
	if audio != nil {
		args = append(args, "-map", fmt.Sprintf("0:%d", audio.Index))
	}
	args = append(args, "-map_metadata", "-1", "-map_chapters", "-1", "-sn", "-dn",
		"-c", "copy")
	if ps := mp4CopyParameterSets(video); ps != "" {
		args = append(args, "-bsf:v", ps)
	}
	if audio != nil {
		args = append(args, "-disposition:a:0", "default")
		if lang := mp4Language(audio.Language); lang != "" {
			args = append(args, "-metadata:s:a:0", "language="+lang)
		}
	}
	if strings.EqualFold(video.Codec, "hevc") {
		// Apple players want the hvc1 sample entry, not hev1.
		args = append(args, "-tag:v", "hvc1")
	}
	return append(args, "-movflags", "+faststart", "-f", "mp4", out)
}

// downloadProfile constrains a client's caps to the MP4 download target:
// H.264/HEVC + AAC/AC3. Empty codecs use that full set.
func downloadProfile(caps core.ClientCaps) core.ClientCaps {
	out := caps
	out.Download = true
	var v []string
	for _, c := range caps.VideoCodecs {
		switch strings.ToLower(c) {
		case "h264", "hevc":
			v = append(v, strings.ToLower(c))
		}
	}
	if len(v) == 0 {
		v = []string{"h264", "hevc"}
	}
	out.VideoCodecs = v
	audio := out.TranscodeAudioCodecs
	if len(audio) == 0 {
		audio = out.AudioCodecs
	}
	var a []string
	for _, c := range audio {
		switch strings.ToLower(c) {
		case "aac", "ac3":
			a = append(a, strings.ToLower(c))
		}
	}
	if len(a) == 0 {
		a = []string{"aac", "ac3"}
	}
	out.AudioCodecs = a
	out.TranscodeAudioCodecs = a
	if len(out.Containers) == 0 {
		out.Containers = []string{"mp4"}
	}
	return out
}

func downloadConvertArgs(spec runSpec, out string) []string {
	dec, info := spec.Decision, spec.Info
	args := buildCodecArgs(spec)
	codec := dec.VideoCodec
	if dec.VideoCopy {
		if v := info.Video(); v != nil {
			codec = v.Codec
		}
	}
	if a := findStream(info, dec.AudioStream, "audio"); a != nil {
		args = append(args, "-disposition:a:0", "default")
		if lang := mp4Language(a.Language); lang != "" {
			args = append(args, "-metadata:s:a:0", "language="+lang)
		}
	}
	if strings.EqualFold(codec, "hevc") {
		tagged := false
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "-tag:v" {
				tagged = true
				break
			}
		}
		if !tagged {
			args = append(args, "-tag:v", "hvc1")
		}
	}
	return append(args, "-movflags", "+faststart", "-f", "mp4", out)
}

// downloadTextArgs adds an embedded selected text track to the finished MP4.
func downloadTextArgs(args []string, info core.MediaInfo, index int, out string) []string {
	sub := pickSubtitle(info, index)
	if sub == nil || sub.External || !IsTextSubtitle(sub.Codec) {
		return args
	}
	filtered := make([]string, 0, len(args)+8)
	for _, arg := range args[:len(args)-1] {
		if arg != "-sn" {
			filtered = append(filtered, arg)
		}
	}
	filtered = append(filtered, "-map", fmt.Sprintf("0:%d", sub.Index), "-c:s", "mov_text", "-disposition:s:0", "default")
	if lang := mp4Language(sub.Language); lang != "" {
		filtered = append(filtered, "-metadata:s:s:0", "language="+lang)
	}
	return append(filtered, out)
}

func (d *DownloadRemuxer) acquireViewerEncode(ctx context.Context, viewerID int64) (func(), error) {
	if viewerID == 0 {
		return func() {}, nil
	}
	d.mu.Lock()
	ch, ok := d.viewerEnc[viewerID]
	if !ok {
		ch = make(chan struct{}, d.viewerLimit)
		d.viewerEnc[viewerID] = ch
	}
	d.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// downloadAudioStream resolves the requested audio stream index, honoring
// an explicit req.AudioStream or req.Options.AudioStream without letting a
// zero-valued DecideOptions override AudioStream: -1.
func downloadAudioStream(req core.DownloadRemuxRequest) int {
	if req.AudioStream > 0 {
		return req.AudioStream
	}
	if req.Options.AudioStream > 0 {
		return req.Options.AudioStream
	}
	if req.AudioStream == 0 && findStream(req.Info, 0, "audio") != nil {
		return 0
	}
	return -1
}

// RemuxDownload implements core.DownloadRemuxer.
func (d *DownloadRemuxer) RemuxDownload(ctx context.Context, req core.DownloadRemuxRequest, progress func(float64)) (string, int64, error) {
	if req.InputURL == "" {
		return "", 0, errors.New("transcode: download: empty input URL")
	}
	video, audio, ok := DownloadCopyable(req.Info, downloadAudioStream(req), req.Caps)
	qualityConversion := video != nil && ((req.Options.MaxHeight > 0 && video.Height > req.Options.MaxHeight) ||
		(req.Options.MaxBitrateKbps > 0 && req.Info.BitrateKbps > req.Options.MaxBitrateKbps))
	if ok && !downloadBurnsImage(req) && !qualityConversion {
		hw := d.m.hardware()
		remux := func(video *core.StreamInfo) (string, int64, error) {
			return d.runDownload(ctx, hw, req, progress, core.EstimateDownloadBytes(req.Info, core.DownloadSourceSize, 0), "remux", hardwareLoad{}, nil,
				func(part string, _ bool) []string {
					return downloadTextArgs(downloadArgs(req.InputURL, video, audio, part), req.Info, req.Options.SubtitleStream, part)
				})
		}
		path, size, err := remux(video)
		if err != nil && ctx.Err() == nil && parameterSetFilterFailed(err.Error(), mp4CopyParameterSets(video)) {
			// The rebuild filter could not read the source record: copy
			// it as it is, as before #783.
			d.m.log.Warn("download parameter set filter failed to start; copying the source record", "err", err)
			kept := *video
			kept.InBandParameterSets = false
			return remux(&kept)
		}
		return path, size, err
	}
	path, size, err := d.convertDownload(ctx, req, progress)
	if err != nil && ctx.Err() == nil && !errors.Is(err, core.ErrDownloadBudget) && !errors.Is(err, ErrVideoTranscodingDisabled) && !errors.As(err, new(*core.DownloadSourceError)) && ok && qualityConversion && !downloadBurnsImage(req) {
		d.m.log.Warn("download quality conversion failed; trying source quality", "err", err)
		return d.runDownload(ctx, d.m.hardware(), req, progress, core.EstimateDownloadBytes(req.Info, core.DownloadSourceSize, 0), "remux", hardwareLoad{}, nil,
			func(part string, _ bool) []string {
				return downloadTextArgs(downloadArgs(req.InputURL, video, audio, part), req.Info, req.Options.SubtitleStream, part)
			})
	}
	return path, size, err
}

func firstImageSubtitle(info core.MediaInfo) *core.StreamInfo {
	for i := range info.Streams {
		s := &info.Streams[i]
		if s.Type == "subtitle" && IsImageSubtitle(s.Codec) {
			return s
		}
	}
	return nil
}

// downloadBurnsImage is true when the request asked to burn and the
// source has a bitmap subtitle. Those cannot ride along in the MP4
// remux, so the download converts and burns (or, without this flag,
// remux/convert drop them).
func downloadBurnsImage(req core.DownloadRemuxRequest) bool {
	sub := pickSubtitle(req.Info, req.Options.SubtitleStream)
	if sub == nil && req.Options.BurnSubtitles {
		sub = firstImageSubtitle(req.Info)
	}
	return sub != nil && IsImageSubtitle(sub.Codec) &&
		(req.Options.BurnSubtitles || req.Options.SubtitleStream >= 0)
}

func (d *DownloadRemuxer) convertDownload(ctx context.Context, req core.DownloadRemuxRequest, progress func(float64)) (string, int64, error) {
	if req.Info.Video() == nil {
		return "", 0, core.ErrDownloadNeedsTranscode
	}
	release, err := d.acquireViewerEncode(ctx, req.ViewerID)
	if err != nil {
		return "", 0, err
	}
	defer release()

	opts := req.Options
	opts.DirectPlay = false
	opts.DirectStream = true
	opts.AudioStream = downloadAudioStream(req)
	if downloadBurnsImage(req) {
		opts.BurnSubtitles = true
		if pickSubtitle(req.Info, opts.SubtitleStream) == nil {
			if sub := firstImageSubtitle(req.Info); sub != nil {
				opts.SubtitleStream = sub.Index
			}
		}
	} else if opts.SubtitleStream == 0 {
		opts.SubtitleStream = -1
	}
	hw := d.m.hardware()
	dlCaps := downloadProfile(req.Caps)
	if d.m.videoTranscodingOffFor(hw) {
		dlCaps.NoVideoTranscode = true
	}
	dec := d.m.decideFor(hw, req.Info, dlCaps, opts)
	if dlCaps.NoVideoTranscode && dec.EncodesVideo(req.Info) {
		return "", 0, ErrVideoTranscodingDisabled
	}
	if dec.Kind == core.DecisionDirectPlay {
		dec.Kind = core.DecisionRemux
		dec.VideoCopy, dec.AudioCopy = req.Info.Video() != nil, true
	}
	dec.Container = ContainerFMP4
	spec := runSpec{Input: req.InputURL, Info: req.Info, Decision: dec, Accel: hw.hw, Features: hw.feat}
	return d.runDownload(ctx, hw, req, progress, core.EstimateDownloadBytes(req.Info, core.DownloadOutputSize, dec.BitrateKbps), "convert", spec.hardwareLoad(), &spec,
		func(part string, softwareDecode bool) []string {
			request := spec
			request.SoftwareDecode = softwareDecode
			args := downloadConvertArgs(request, part)
			if !dec.BurnSubtitles {
				args = downloadTextArgs(args, req.Info, opts.SubtitleStream, part)
			}
			return args
		})
}

func (d *DownloadRemuxer) runDownload(ctx context.Context, hw *hardwareState, req core.DownloadRemuxRequest, progress func(float64), est int64, kind string, load hardwareLoad, convert *runSpec, argsFn func(part string, softwareDecode bool) []string) (string, int64, error) {
	// Reclaim adopted orphans that crossed staleDownloadAge before
	// handing out more budget (runtime expiry; see expireStaleAdopted).
	d.expireStaleAdopted(time.Now())
	select {
	case d.sem <- struct{}{}:
		defer func() { <-d.sem }()
	case <-ctx.Done():
		return "", 0, ctx.Err()
	}
	if kind == "convert" {
		jobCtx, slot, err := d.m.acquirePrioritySlot(ctx, SlotBackground, false)
		if err != nil {
			return "", 0, err
		}
		ctx = jobCtx
		defer slot()
	}

	final := filepath.Join(d.dir, "dl-"+randomHex(8)+".mp4")
	part := final + ".part"
	d.mu.Lock()
	remaining := d.budget - d.used
	if est == 0 {
		// Start unknown files with at most 16 MiB, then charge growth
		// against the same pool as every other in-flight file.
		est = min(16<<20, remaining)
	}
	if est <= 0 || est > remaining {
		d.mu.Unlock()
		return "", 0, core.ErrDownloadBudget
	}
	d.used += est
	d.mu.Unlock()
	reserved := est
	grow := func(size int64) error {
		d.mu.Lock()
		defer d.mu.Unlock()
		if size <= reserved {
			return nil
		}
		if size-reserved > d.budget-d.used {
			return core.ErrDownloadBudget
		}
		d.used += size - reserved
		reserved = size
		return nil
	}
	defer func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if reserved == 0 {
			return
		}
		// Preserve the actual charge when cleanup cannot remove the partial.
		file := downloadFile{bytes: reserved}
		if info, err := os.Stat(part); err == nil {
			d.used += info.Size() - reserved
			file.bytes = info.Size()
		}
		d.removeDownloadLocked(part, file)
	}()

	if convert != nil && convert.embeddedTextBurn() != nil {
		dir, err := os.MkdirTemp(d.dir, "burn-")
		if err != nil {
			return "", 0, err
		}
		defer os.RemoveAll(dir)
		if err := d.m.prepareTextBurn(ctx, convert, hw.ffmpeg, dir, "", d.m.opts.stallTimeout, nil); err != nil {
			return "", 0, err
		}
	}

	var stderr bytes.Buffer
	cmd := Command{
		Path:         hw.ffmpeg,
		hardwareLoad: load, hardwareDevice: hw.hw.Device,
		Args:   argsFn(part, false),
		Stderr: &stderr,
	}
	if progress != nil && req.Info.Duration > 0 {
		cmd.Stdout = &progressWriter{dur: req.Info.Duration, fn: progress}
	}
	d.m.log.Info("download "+kind+" starting", "input", req.InputURL, "estimateBytes", est)
	err := d.runDownloadWatched(ctx, cmd, part, grow)
	if errors.Is(err, errVAAPIUHDDecodeBusy) {
		stderr.Reset() // judge the second run by its own words
		cmd.Args = argsFn(part, true)
		err = d.runDownloadWatched(ctx, cmd, part, grow)
	}
	if ctx.Err() != nil {
		return "", 0, ctx.Err()
	}
	broke := sourceBroke(stderr.String())
	if err != nil {
		stalled := errors.Is(err, errDownloadStalled)
		if convert != nil && looksLikeEncoderFailure(stderr.String(), *convert) {
			broke = false // an encoder's own read and write errors have the same words
		}
		err = fmt.Errorf("transcode: download %s: %w: %s", kind, err, strings.TrimSpace(stderr.String()))
		if stalled || broke {
			err = &core.DownloadSourceError{Err: err}
		}
		return "", 0, err
	}
	// ffmpeg also ends without an error when its source stops.
	length, whole := d.wholeDownload(ctx, hw, part, req.Info.Duration)
	if !whole && (broke || req.EndedAt == 0 || (length-req.EndedAt).Abs() > 2*time.Second) {
		d.m.log.Warn("download ends before the film does", "kind", kind, "length", length, "film", req.Info.Duration, "readFailed", broke)
		if broke {
			length = 0
		}
		return "", 0, &core.DownloadSourceError{EndedAt: length, Err: fmt.Errorf("transcode: download %s: %w", kind, errDownloadCut)}
	}
	st, err := os.Stat(part)
	if err != nil {
		return "", 0, fmt.Errorf("transcode: download %s output: %w", kind, err)
	}
	if err := grow(st.Size()); err != nil {
		return "", 0, err
	}
	if err := os.Rename(part, final); err != nil {
		return "", 0, fmt.Errorf("transcode: download %s rename: %w", kind, err)
	}
	d.mu.Lock()
	d.used += st.Size() - reserved
	d.files[final] = downloadFile{bytes: st.Size()}
	reserved = 0
	d.mu.Unlock()
	if progress != nil {
		progress(1)
	}
	return final, st.Size(), nil
}

// errDownloadCut is a file that ends before the film does.
var errDownloadCut = errors.New("the source ended before the film did")

// wholeDownload reports whether the picture of a finished file lasts as long as
// the film, but for a hundredth. A length that nobody can tell proves nothing.
func (d *DownloadRemuxer) wholeDownload(ctx context.Context, hw *hardwareState, path string, film time.Duration) (time.Duration, bool) {
	if film <= 0 {
		return 0, true
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var out bytes.Buffer
	err := d.m.runner.Run(ctx, Command{Path: hw.ffprobe, Stdout: &out, Stderr: io.Discard, Args: []string{"-v", "error",
		"-select_streams", "v:0", "-show_entries", "stream=duration", "-of", "default=noprint_wrappers=1:nokey=1", path}})
	seconds, parseErr := strconv.ParseFloat(strings.TrimSpace(out.String()), 64)
	if err != nil || parseErr != nil || seconds <= 0 {
		d.m.log.Debug("length of a finished download is unknown", "err", errors.Join(err, parseErr))
		return 0, true
	}
	length := time.Duration(seconds * float64(time.Second))
	return length, length+max(3*time.Second, film/100) >= film
}

// sourceBroke reports that ffmpeg said it could not read its source to the end.
func sourceBroke(stderr string) bool {
	for _, sign := range []string{"ended prematurely", "ends prematurely", "partial file", "Input/output error", "HTTP error", "Server returned", "Connection "} {
		if strings.Contains(stderr, sign) {
			return true
		}
	}
	return false
}

// ReleaseDownload implements core.DownloadRemuxer.
func (d *DownloadRemuxer) ReleaseDownload(path string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if file, ok := d.files[path]; ok {
		d.removeDownloadLocked(path, file)
	}
}

func (d *DownloadRemuxer) removeDownloadLocked(path string, file downloadFile) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		file.removePending = true
		d.files[path] = file
		return
	}
	delete(d.files, path)
	d.used -= file.bytes
	_ = os.Remove(path + ".retain")
}

// RetainDownload binds a completed file to its queue retention. The small
// marker also protects it from boot orphan cleanup before the queue is loaded.
func (d *DownloadRemuxer) RetainDownload(path string, expires time.Time) error {
	if filepath.Dir(path) != d.dir || !isRemuxDownloadFile(filepath.Base(path)) || strings.HasSuffix(path, ".part") {
		return errors.New("transcode: invalid retained download")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	file, ok := d.files[path]
	if !ok || file.removePending {
		return os.ErrNotExist
	}
	if err := os.WriteFile(path+".retain", []byte(expires.UTC().Format(time.RFC3339Nano)), 0o600); err != nil {
		return err
	}
	file.adoptedAt = time.Time{}
	d.files[path] = file
	return nil
}

// retainedDownload is shared by boot and runtime orphan cleanup.
func retainedDownload(path string, now time.Time) bool {
	data, err := os.ReadFile(path + ".retain")
	if err != nil {
		return false
	}
	expires, err := time.Parse(time.RFC3339Nano, string(data))
	return err == nil && now.Before(expires)
}

// UsedBytes is the budget currently held by finished and in-flight
// downloads (tests and diagnostics).
func (d *DownloadRemuxer) UsedBytes() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.used
}

// progressWriter turns ffmpeg -progress output into fractions.
type progressWriter struct {
	buf    []byte
	parser progressParser
	dur    time.Duration
	fn     func(float64)
}

func (w *progressWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		line := string(w.buf[:i])
		w.buf = w.buf[i+1:]
		if pr, done := w.parser.line(line); done && w.dur.Seconds() > 0 {
			f := pr.OutTime.Seconds() / w.dur.Seconds()
			if f < 0 {
				f = 0
			}
			if f > 1 {
				f = 1
			}
			w.fn(f)
		}
	}
	return len(p), nil
}
