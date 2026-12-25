package app

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

const plexHashBlock = 64 << 10

// plexMediaHash is the name Plex gives a media file's bundle: the file size
// and the SHA-1 of its first and last 64 KiB, hashed together.
func plexMediaHash(r io.ReaderAt, size int64) (string, error) {
	if size < plexHashBlock {
		return "", errors.New("file is too small for a preview bundle")
	}
	signature := strconv.FormatInt(size, 10)
	block := make([]byte, plexHashBlock)
	for _, at := range []int64{0, size - plexHashBlock} {
		if _, err := io.ReadFull(io.NewSectionReader(r, at, plexHashBlock), block); err != nil {
			return "", err
		}
		sum := sha1.Sum(block)
		signature += hex.EncodeToString(sum[:])
	}
	sum := sha1.Sum([]byte(signature))
	return hex.EncodeToString(sum[:]), nil
}

// storedPreview finds the preview index a Plex server, or a tool that writes
// into its Media folder, already made for the local file behind input.
func (a *App) storedPreview(input string) string {
	root := a.cfg.Read().Transcode.PlexMediaDir
	if root == "" {
		return ""
	}
	var path string
	a.playback.WithLocalFile(input, func(file *os.File) {
		info, err := file.Stat()
		if err != nil {
			return
		}
		hash, err := plexMediaHash(file, info.Size())
		if err != nil {
			a.log.Debug("stored seek previews unavailable", "err", err)
			return
		}
		path = filepath.Join(root, "localhost", hash[:1], hash[1:]+".bundle", "Contents", "Indexes", "index-sd.bif")
	})
	return path
}
