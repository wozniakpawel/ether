package segcache

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// On-disk layout (all under the cache root):
//
//	pins.json                         persisted pins {"version":1,"pins":{id:[reasons]}}
//	data/<hh>/<h32>/release.json      {"version":1,"releaseId":"<real id>"}
//	data/<hh>/<h32>/<n>.seg           segment n: 16-byte header + payload
//	**/*.tmp                          in-flight writes; removed on Open
//
// <h32> is the hex of the first 16 bytes of SHA-256(releaseID) and <hh> its
// first two characters, fanning release directories out over 256 subdirs.
//
// Segment header: magic "ESG1" | CRC-32C(payload) uint32 LE | payload length
// uint64 LE. Files are written to a temp file and renamed into place, so a
// reader only ever sees a complete version; the checksum additionally guards
// against files torn by a power loss (we do not fsync every segment).

const (
	dataDirName  = "data"
	metaFileName = "release.json"
	pinsFileName = "pins.json"
	segExt       = ".seg"
	tmpExt       = ".tmp"
	headerSize   = 16
)

var (
	headerMagic = [4]byte{'E', 'S', 'G', '1'}
	castagnoli  = crc32.MakeTable(crc32.Castagnoli)
	errCorrupt  = errors.New("corrupt cache file")
)

type releaseMeta struct {
	Version   int    `json:"version"`
	ReleaseID string `json:"releaseId"`
}

type pinsFile struct {
	Version int                 `json:"version"`
	Pins    map[string][]string `json:"pins"`
}

// LocalDataEmpty reports whether a cache has no segment directory entries.
// Treat unreadable data as potentially populated when choosing a startup path.
func LocalDataEmpty(dir string) bool {
	f, err := os.Open(filepath.Join(dir, dataDirName))
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	_, err = f.Readdirnames(1)
	return err == io.EOF
}

// releaseDirRel returns the release directory relative to the data dir.
func releaseDirRel(releaseID string) string {
	sum := sha256.Sum256([]byte(releaseID))
	h := hex.EncodeToString(sum[:16])
	return filepath.Join(h[:2], h)
}

func segName(seg int) string { return strconv.Itoa(seg) + segExt }

// parseSegName returns the segment number of a canonical "<n>.seg" name.
func parseSegName(name string) (int, bool) {
	s, ok := strings.CutSuffix(name, segExt)
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || strconv.Itoa(n) != s {
		return 0, false
	}
	return n, true
}

// writeSegmentTemp writes header+data to a new temp file in dir and returns
// its path. The caller renames it into place.
func writeSegmentTemp(dir string, seg int, head, data []byte) (string, error) {
	f, err := os.CreateTemp(dir, segName(seg)+".*"+tmpExt)
	if err != nil {
		return "", err
	}
	err = writeSegmentParts(f, head, data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// writeSegmentParts writes the file header for a payload of head followed by
// data, then the payload, without joining head and data. The header and head
// go out in one write; a head of up to segmentHeadInline bytes needs no
// allocation.
func writeSegmentParts(f io.Writer, head, data []byte) error {
	var inline [headerSize + segmentHeadInline]byte
	b := inline[:0]
	if len(head) > segmentHeadInline {
		b = make([]byte, 0, headerSize+len(head))
	}
	b = append(b, headerMagic[:]...)
	b = binary.LittleEndian.AppendUint32(b, crc32.Update(crc32.Checksum(head, castagnoli), castagnoli, data))
	b = binary.LittleEndian.AppendUint64(b, uint64(len(head))+uint64(len(data)))
	b = append(b, head...)
	if _, err := f.Write(b); err != nil {
		return err
	}
	_, err := f.Write(data)
	return err
}

// segmentHeadInline covers the stream engine's largest segment header (27
// bytes and a name of at most 1,024).
const segmentHeadInline = 27 + 1024

// readSegment reads and verifies a segment file whose payload is expected to
// be size bytes. It returns fs.ErrNotExist (wrapped) for missing files and
// errCorrupt for anything that fails verification.
func readSegment(path string, size int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	var header [headerSize]byte
	if err := readSegmentBytes(f, header[:]); err != nil {
		return nil, err
	}
	if size < 0 || int64(int(size)) != size || st.Size()-headerSize != size ||
		[4]byte(header[:4]) != headerMagic || binary.LittleEndian.Uint64(header[8:]) != uint64(size) {
		return nil, errCorrupt
	}
	// Playback caches and response views can hold the payload for different
	// lifetimes. Give them a single owned buffer, sized to the verified record
	// rather than retaining the header and any spare ReadFile capacity.
	payload := make([]byte, int(size))
	if err := readSegmentBytes(f, payload); err != nil {
		return nil, err
	}
	var trailing [1]byte
	if _, err := io.ReadFull(f, trailing[:]); err != io.EOF {
		if err != nil {
			return nil, err
		}
		return nil, errCorrupt
	}
	if binary.LittleEndian.Uint32(header[4:8]) != crc32.Checksum(payload, castagnoli) {
		return nil, errCorrupt
	}
	return payload, nil
}

func decodeSegment(b []byte, size int64) ([]byte, error) {
	if size < 0 || int64(int(size)) != size || len(b) < headerSize || int64(len(b)) != size+headerSize || [4]byte(b[:4]) != headerMagic {
		return nil, errCorrupt
	}
	if binary.LittleEndian.Uint64(b[8:16]) != uint64(size) {
		return nil, errCorrupt
	}
	payload := make([]byte, int(size))
	copy(payload, b[headerSize:])
	if binary.LittleEndian.Uint32(b[4:8]) != crc32.Checksum(payload, castagnoli) {
		return nil, errCorrupt
	}
	return payload, nil
}

func readSegmentBytes(f io.Reader, b []byte) error {
	_, err := io.ReadFull(f, b)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return errCorrupt
	}
	return err
}

// peekSegment reads a segment file's header and the first n payload bytes,
// checking the magic, the recorded length and the file size against size.
// The payload checksum is not verified (that needs the whole payload).
func peekSegment(path string, size int64, n int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return peekOpenSegment(f, size, n)
}

func peekOpenSegment(f cacheFile, size int64, n int) ([]byte, error) {
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Size() != size+headerSize {
		return nil, errCorrupt
	}
	want := headerSize + int(min(int64(n), size))
	b := make([]byte, want)
	if err := readSegmentBytes(f, b); err != nil {
		return nil, err
	}
	if [4]byte(b[:4]) != headerMagic || binary.LittleEndian.Uint64(b[8:16]) != uint64(size) {
		return nil, errCorrupt
	}
	return b[headerSize:], nil
}

// writeFileAtomic writes data to path via a temp file in the same directory
// and a rename. Nothing here is synced: the pieces aren't either, a file torn
// by a power cut reads as corrupt and its film is fetched again. The first
// piece of a film, for which somebody waits, comes after its release.json, and
// a sync takes as long as a busy hard disk likes.
func writeFileAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*"+tmpExt)
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func writeReleaseMeta(dir, releaseID string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(releaseMeta{Version: 1, ReleaseID: releaseID})
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, metaFileName), b)
}

func readReleaseMeta(dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, metaFileName))
	if err != nil {
		return "", err
	}
	var m releaseMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return "", fmt.Errorf("decode %s: %w: %w", metaFileName, errCorrupt, err)
	}
	if m.Version != 1 || m.ReleaseID == "" {
		return "", fmt.Errorf("decode %s: invalid metadata version or release id: %w", metaFileName, errCorrupt)
	}
	return m.ReleaseID, nil
}
