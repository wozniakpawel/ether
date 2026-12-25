package transcode

import (
	"fmt"
	"strings"
)

var errSoftwareEncoderBusy = fmt.Errorf("software encoder memory in use: %w", &EncoderCapacityError{Running: 1})

// Inspect the actual output codecs after input selection. The selected device
// can differ from the encoder (for example, hardware decode with libx264).
// Raw frame pipes and JPEG previews are auxiliary outputs. The playback
// encoder owns the reservation.
func softwareEncode(c Command) bool {
	video, audio := softwareOutputs(c)
	return video || audio
}

// softwareVideoEncode is the part that needs an encoder's memory. Converting
// only the sound takes a few megabytes.
func softwareVideoEncode(c Command) bool {
	video, _ := softwareOutputs(c)
	return video
}

func softwareOutputs(c Command) (video, audio bool) {
	if c.hardwareProbe || c.hardwareBackend != "" || c.audioForHardwareVideo {
		return false, false
	}
	var rawFrames bool
	input := false
	for i := 0; i+1 < len(c.Args); i++ {
		arg, value := c.Args[i], c.Args[i+1]
		if arg == "-i" {
			input = true
			i++
			continue
		}
		if !input {
			continue
		}
		switch {
		case arg == "-c:v" || strings.HasPrefix(arg, "-c:v:"):
			switch value {
			case "copy", "mjpeg":
			case "rawvideo":
				rawFrames = true
			default:
				if hardwareVideoBackend(value) != "" {
					return false, false
				}
				video = true
			}
			i++
		case arg == "-c:a" || strings.HasPrefix(arg, "-c:a:"):
			audio = audio || value != "copy"
			i++
		}
	}
	return video, audio && !rawFrames
}

// hardwareVideoBackend returns the backend for a hardware encoder, when known.
func hardwareVideoBackend(codec string) string {
	for _, name := range [...]string{AccelVAAPI, AccelQSV, AccelAMF, AccelNVENC, AccelVideoToolbox} {
		if strings.HasSuffix(codec, "_"+name) {
			return name
		}
	}
	return ""
}
