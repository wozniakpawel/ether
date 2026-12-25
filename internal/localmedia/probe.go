package localmedia

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// ProbeVersion is the stored-probe format generation. A stored probe
// with a different version is treated as absent and re-probed by the
// next scan job.
const ProbeVersion = 1

// Probe is the one cheap read of a local file at import (spec item 6):
// the full ffprobe MediaInfo (codecs, resolution, HDR10/HLG/Dolby
// Vision profile, audio and subtitle tracks with language and forced
// flags, chapters, duration) plus the derived facts frontends label
// but ffprobe does not name directly: Atmos, DTS:X, and signs/songs
// subtitle tracks.
type Probe struct {
	Version int            `json:"v"`
	Info    core.MediaInfo `json:"info"`
	Atmos   bool           `json:"atmos,omitempty"`
	DTSX    bool           `json:"dtsx,omitempty"`
	FromArr bool           `json:"fromArr,omitempty"`
	// SignsSongs lists subtitle stream indexes (into Info.Streams)
	// whose title marks them as signs-and-songs tracks.
	SignsSongs []int `json:"signsSongs,omitempty"`
}

// NewProbe wraps a probed MediaInfo, deriving Atmos, DTS:X and
// signs/songs facts from its streams.
func NewProbe(info core.MediaInfo) Probe {
	p := Probe{Version: ProbeVersion, Info: info}
	p.Info.Estimated = false
	// Keyframes and copy timelines are session artefacts, not import
	// facts; never persist them.
	p.Info.Keyframes, p.Info.CopyTimeline = nil, nil
	for i, st := range p.Info.Streams {
		switch st.Type {
		case "audio":
			if IsAtmosStream(st) {
				p.Atmos = true
			}
			if IsDTSXStream(st) {
				p.DTSX = true
			}
		case "subtitle":
			if IsSignsSongsStream(st) {
				p.SignsSongs = append(p.SignsSongs, i)
			}
		}
	}
	return p
}

// probeResolution records the first video stream's nominal tier.
func probeResolution(raw string) int {
	p, ok := ParseProbe(raw)
	if !ok {
		return 0
	}
	v := p.Info.Video()
	if v == nil {
		return 0
	}
	switch {
	case v.Width >= 7680 || v.Height >= 4320:
		return 4320
	case v.Width == 2048 && v.Height == 858, v.Width == 2560 && v.Height == 1376:
		return 1440
	default:
		return core.ResolutionTier(v.Width, v.Height)
	}
}

// Marshal renders the probe for SetProbe.
func (p Probe) Marshal() (json.RawMessage, error) { return json.Marshal(p) }

// ParseProbe reads a stored probe. ok is false for empty, corrupt or
// other-version data.
func ParseProbe(raw string) (Probe, bool) {
	if raw == "" {
		return Probe{}, false
	}
	var p Probe
	if json.Unmarshal([]byte(raw), &p) != nil || p.Version != ProbeVersion {
		return Probe{}, false
	}
	for i := range p.Info.Streams {
		p.Info.Streams[i].InferSubtitleHearingImpaired()
	}
	return p, true
}

// IsAtmosStream reports a Dolby Atmos audio stream: E-AC-3 JOC or
// TrueHD with Atmos, as ffprobe names them in Profile or the track
// title (the same evidence the Vela frontend accepts).
func IsAtmosStream(st core.StreamInfo) bool {
	if st.Type != "audio" {
		return false
	}
	return strings.Contains(strings.ToLower(st.Profile), "atmos") ||
		strings.Contains(strings.ToLower(st.Title), "atmos")
}

// IsDTSXStream reports a DTS:X audio stream. ffprobe names its
// profile "DTS:X" (or "DTS-HD MA + DTS:X"); some muxers only carry it
// in the track title.
func IsDTSXStream(st core.StreamInfo) bool {
	if st.Type != "audio" {
		return false
	}
	prof := strings.ToLower(st.Profile)
	return strings.Contains(prof, "dts:x") || strings.Contains(prof, "dts-x") ||
		strings.Contains(strings.ToLower(st.Title), "dts:x") ||
		strings.Contains(strings.ToLower(st.Title), "dts-x")
}

// IsSignsSongsStream reports a signs-and-songs subtitle track, as
// anime muxers title them.
func IsSignsSongsStream(st core.StreamInfo) bool {
	if st.Type != "subtitle" {
		return false
	}
	t := strings.ToLower(st.Title)
	return strings.Contains(t, "signs") && strings.Contains(t, "songs") ||
		strings.Contains(t, "signs/songs") || strings.Contains(t, "s/s")
}

// HDRKind names the HDR flavour of the primary video stream in plain
// terms: "dolby-vision", "hdr10", "hlg" or "" for SDR/unknown.
func (p Probe) HDRKind() string {
	v := p.Info.Video()
	if v == nil {
		return ""
	}
	switch {
	case v.DolbyVision:
		return "dolby-vision"
	case v.ColorTransfer == "smpte2084":
		return "hdr10"
	case v.ColorTransfer == "arib-std-b67":
		return "hlg"
	}
	return ""
}

// ApplyTo overrides the file-name facts of a release with probe facts
// (spec item 6: LocalReleases uses the probe over the name). Only
// facts the probe actually read are written; a probe that never saw
// a video stream leaves the name's claims alone.
func (p Probe) ApplyTo(info *core.ReleaseInfo) {
	if info == nil {
		return
	}
	if v := p.Info.Video(); v != nil {
		if tier := core.ResolutionTier(v.Width, v.Height); tier > 0 {
			info.Height = tier
		}
		if v.Codec != "" {
			info.VideoCodec = v.Codec
		}
		info.HDR10 = v.ColorTransfer == "smpte2084" || info.HDR10 && v.ColorTransfer == ""
		info.DolbyVision = v.DolbyVision
	}
	audioSeen := false
	var langs []string
	for _, st := range p.Info.Streams {
		if st.Type != "audio" {
			continue
		}
		if !audioSeen {
			audioSeen = true
			if st.Codec != "" {
				info.AudioCodec = st.Codec
			}
			if st.ChannelLayout != "" {
				info.Channels = st.ChannelLayout
			}
		}
		if st.Language != "" {
			langs = append(langs, st.Language)
		}
	}
	if audioSeen {
		info.Atmos = p.Atmos
		if len(langs) > 0 {
			info.Languages = langs
		}
	}
	if p.Info.Container != "" {
		info.Container = p.Info.Container
	}
}

// ClientMediaInfo prepares the stored MediaInfo for frontend metadata and
// edition responses, filling Size/FileSize from the file row when absent and
// propagating probe-level Atmos/DTS:X flags onto untagged primary audio streams.
func (p Probe) ClientMediaInfo(fileSize int64) core.MediaInfo {
	info := p.Info
	if info.Size <= 0 && fileSize > 0 {
		info.Size = fileSize
	}
	if info.FileSize <= 0 && info.Size > 0 {
		info.FileSize = info.Size
	}
	if len(info.Streams) > 0 {
		streams := make([]core.StreamInfo, len(info.Streams))
		copy(streams, info.Streams)
		if p.Atmos || p.DTSX {
			hasAtmos, hasDTSX := false, false
			for _, st := range streams {
				if IsAtmosStream(st) {
					hasAtmos = true
				}
				if IsDTSXStream(st) {
					hasDTSX = true
				}
			}
			for i := range streams {
				if streams[i].Type != "audio" {
					continue
				}
				if p.Atmos && !hasAtmos {
					if streams[i].Profile == "" {
						streams[i].Profile = "Dolby Atmos"
					} else {
						streams[i].Profile += " + Dolby Atmos"
					}
					hasAtmos = true
				}
				if p.DTSX && !hasDTSX && strings.HasPrefix(strings.ToLower(streams[i].Codec), "dts") {
					if streams[i].Profile == "" {
						streams[i].Profile = "DTS:X"
					} else {
						streams[i].Profile += " + DTS:X"
					}
					hasDTSX = true
				}
			}
		}
		info.Streams = streams
	}
	return info
}

// FileProbe returns a file's stored probe, ok=false until the scan
// job has probed it. One indexed row read.
func (s *Service) FileProbe(ctx context.Context, fileID int64) (Probe, bool, error) {
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return Probe{}, false, err
	}
	p, ok := ParseProbe(f.Probe)
	return p, ok, nil
}

// MediaInfoOf returns a file's probed MediaInfo for frontend media
// info, ok=false when the file has not been probed.
func (s *Service) MediaInfoOf(ctx context.Context, fileID int64) (core.MediaInfo, bool, error) {
	stack, err := s.stackManifest(ctx, fileID)
	if err != nil {
		return core.MediaInfo{}, false, err
	}
	if len(stack.members) > 0 {
		info, ok := stack.mediaInfo()
		return info, ok, nil
	}
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return core.MediaInfo{}, false, err
	}
	info, ok := localFileMediaInfo(f, stack)
	return info, ok, nil
}

func localFileMediaInfo(f File, stack stackManifest) (core.MediaInfo, bool) {
	if len(stack.members) > 0 {
		return stack.mediaInfo()
	}
	p, ok := ParseProbe(f.Probe)
	if !ok {
		return core.MediaInfo{}, false
	}
	info := p.ClientMediaInfo(f.Size)
	info.UnmappedEpisodeTimeline = len(f.Episodes) > 1
	return info, true
}

// ReleaseMediaInfo returns the stored MediaInfo for a native local-file
// release ("local-file:<id>"), ok=false when rel is not a local file or has no
// stored probe. Reads indexed metadata only.
func (s *Service) ReleaseMediaInfo(ctx context.Context, rel core.Release) (core.MediaInfo, bool) {
	if s == nil {
		return core.MediaInfo{}, false
	}
	fileID, ok := ParseGUID(rel.GUID)
	if !ok {
		return core.MediaInfo{}, false
	}
	var info core.MediaInfo
	var loaded bool
	if page, ok := ctx.Value(releasePageKey{}).(releasePage); ok && page.service == s {
		facts, found := page.media[fileID]
		if found {
			if !facts.found {
				return core.MediaInfo{}, false
			}
			info, loaded = core.CloneMediaInfo(facts.info), true
		}
	}
	if !loaded {
		var err error
		info, ok, err = s.MediaInfoOf(ctx, fileID)
		if err != nil || !ok {
			return core.MediaInfo{}, false
		}
	}
	if rel.Size > info.Size {
		info.Size = rel.Size
		info.FileSize = rel.Size
	}
	return info, true
}

// ArrPlaybackFacts distinguishes an indexed recording from ordinary local
// media. A managed recording with missing facts must wait for reconciliation.
func (s *Service) ArrPlaybackFacts(ctx context.Context, rel core.Release) (core.MediaInfo, bool) {
	fileID, ok := ParseGUID(rel.GUID)
	if !ok || !rel.GrantedLocalFile() {
		return core.MediaInfo{}, false
	}
	file, err := s.GetFile(ctx, fileID)
	if err != nil || !file.ArrManaged() || file.Kind != KindVideo {
		return core.MediaInfo{}, false
	}
	stack, err := s.stackManifest(ctx, fileID)
	if err != nil || s.validateRelease(ctx, file, stack, rel.GUID, rel.ID) != nil {
		return core.MediaInfo{}, true
	}
	if len(stack.members) > 0 {
		info, _ := stack.mediaInfo()
		return info, true
	}
	probe, ok := ParseProbe(file.Probe)
	if !ok {
		// Arr described another version of this file. Its own facts are not
		// stored yet, so this play reads them like any other local file's.
		return core.MediaInfo{}, false
	}
	info := probe.ClientMediaInfo(file.Size)
	info.UnmappedEpisodeTimeline = len(file.Episodes) > 1
	return info, true
}

// probeKindEligible: video files and .iso images are probed at the
// file itself; disc folders at their main feature (see DiscFeature);
// .strm files are never opened by import work (spec item 7, Arr
// parity).
func probeKindEligible(k Kind) bool { return k == KindVideo || k == KindDisc }

// FilesNeedingProbe lists files of one root that have no usable
// stored probe — new files, changed files (their probe is cleared
// when the scanner sees new bytes), and other-version probes. An
// unchanged file with a current probe is never listed, so it is
// never re-probed. Scan-job only.
func (s *Service) FilesNeedingProbe(ctx context.Context, rootID int64, limit int) ([]File, error) {
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	return s.filesNeedingProbe(ctx, rootID, 0, limit, false, "", false)
}

func probeCandidateFilter(rootID int64, retryFailed bool, retryDir string, arrOnly bool) (string, []any) {
	// Ignored files are skipped, except stacked parts (they are
	// stored ignored) whose durations the release needs. The probe
	// filter lives in SQL (with LIMIT) so a huge library never
	// streams its rows to find unprobed files; ParseProbe below is
	// the final guard. The version prefix mirrors Probe.Marshal.
	q := ` FROM local_files f
		WHERE f.root_id=? AND f.missing_since=0 AND f.unreadable=0 AND f.kind IN (?,?)
				AND NOT (f.kind=? AND lower(f.relpath) LIKE '%.iso')
		AND (f.probe IS NULL OR f.probe='' OR substr(f.probe,1,7)<>'{"v":1,'
			OR (f.arr_revision<>'' AND f.probe LIKE '%"estimated":true%'))
		AND (f.match_state<>'ignored' OR EXISTS (SELECT 1 FROM local_file_parts p
			JOIN local_files o ON o.id=p.file_id WHERE o.root_id=f.root_id AND p.relpath=f.relpath))`
	args := []any{rootID, int(KindVideo), int(KindDisc), int(KindDisc)}
	if arrOnly {
		q += ` AND f.arr_revision<>''`
	}
	switch {
	case !retryFailed:
		q += ` AND f.probe_failed=0`
	case retryDir != "":
		q += ` AND (f.probe_failed=0 OR f.dir=? OR substr(f.dir, 1, length(CAST(? AS TEXT)))=?)`
		prefix := retryDir + "/"
		args = append(args, retryDir, prefix, prefix)
	}
	return q, args
}

func (s *Service) countProbeCandidates(ctx context.Context, rootID int64, retryFailed bool, retryDir string, arrOnly bool) (int, error) {
	filter, args := probeCandidateFilter(rootID, retryFailed, retryDir, arrOnly)
	var total int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*)`+filter, args...).Scan(&total)
	return total, err
}

func (s *Service) filesNeedingProbe(ctx context.Context, rootID, after int64, limit int, retryFailed bool, retryDir string, arrOnly bool) ([]File, error) {
	filter, args := probeCandidateFilter(rootID, retryFailed, retryDir, arrOnly)
	rows, err := s.db.QueryContext(ctx, `SELECT `+fileCols+filter+` AND f.id>? ORDER BY f.id LIMIT ?`, append(args, after, limit)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []File
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		if probe, ok := ParseProbe(f.Probe); ok && (!f.ArrManaged() || !probe.Info.Estimated) {
			continue
		}
		out = append(out, f)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// Recheck queued work after a concurrent scan may have changed the file.
func (s *Service) isProbeCandidate(ctx context.Context, f File, retryFailed bool, retryDir string, arrOnly bool) (bool, error) {
	filter, args := probeCandidateFilter(f.RootID, retryFailed, retryDir, arrOnly)
	var eligible bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+filter+` AND `+probeFileVersion+`)`,
		append(args, probeVersionArgs(f)...)...).Scan(&eligible)
	return eligible, err
}

// Only write a result to the file version that was handed to the prober.
const probeFileVersion = `id=? AND relpath=? AND disk_relpath=? AND size=? AND mtime=? AND key_volume=? AND key_index=?
	AND missing_since=0 AND unreadable=0 AND arr_revision=?`

func probeVersionArgs(f File) []any {
	return []any{f.ID, f.RelPath, f.DiskRelPath, f.Size, timeNano(f.ModTime), int64(f.Key.Volume), int64(f.Key.Index), f.indexed.IndexRevision} //nolint:gosec
}

type probeCompletion struct {
	attempted      bool
	storedID       int64
	failureChanged bool
}

// persistProbe records either outcome against the snapshot handed to the
// prober. A result overtaken by a version change or another write is ignored.
func (s *Service) persistProbe(ctx context.Context, f File, raw json.RawMessage) (probeCompletion, error) {
	var set string
	var args []any
	failed := raw == nil
	if failed {
		if f.probeFailed {
			return probeCompletion{}, nil
		}
		set = "probe_failed=1"
	} else {
		set = "probe=?, probe_failed=0, personal_runtime=?, video_resolution=?"
		args = append(args, string(raw), int64(probeDuration(string(raw))), probeResolution(string(raw)))
	}
	args = append(args, s.now().Unix(), f.Probe, b2i(f.probeFailed))
	args = append(args, probeVersionArgs(f)...)
	q := `UPDATE local_files SET ` + set + `, updated_at=?
		WHERE COALESCE(probe,'')=? AND probe_failed=? AND ` + probeFileVersion
	exec := s.db.ExecContext
	var tx *sql.Tx
	if scanEpoch(ctx) != 0 {
		var err error
		tx, err = s.db.BeginTx(ctx, nil)
		if err != nil {
			return probeCompletion{}, err
		}
		defer tx.Rollback()
		if err := s.fenceScan(ctx, tx, f.RootID); err != nil {
			return probeCompletion{}, err
		}
		exec = tx.ExecContext
	}
	result, err := exec(ctx, q, args...)
	if err != nil {
		return probeCompletion{}, err
	}
	n, err := result.RowsAffected()
	if err == nil && tx != nil {
		err = tx.Commit()
	}
	if err != nil || n == 0 {
		return probeCompletion{}, err
	}
	out := probeCompletion{failureChanged: failed != f.probeFailed}
	if !failed {
		out.storedID = f.ID
	}
	return out, nil
}
