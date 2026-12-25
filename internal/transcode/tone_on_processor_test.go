package transcode

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// toneCard is a graphics card that decodes 4K HDR, takes the HDR out and
// encodes, but for what a test takes away.
func toneCard(name string, without func(*hardwareState)) *hardwareState {
	st := &hardwareState{feat: testFeatures(), hw: core.HWAccel{Name: name, Encoders: []string{"h264_" + name}}}
	switch name {
	case AccelVAAPI:
		st.hw.Device = "/dev/dri/renderD128"
		st.feat.vaapiToneMap = func(vaapiToneKey) vaapiToneMethod { return vaapiToneVPP }
	case AccelAMF:
		st.hw.AMFScale, st.hw.AMFToneMap = "scale_d3d11", "tonemap_d3d11"
	case AccelNVENC:
		st.feat.hwaccels["cuda"] = true
		st.feat.filters["tonemap_cuda"], st.feat.filters["scale_cuda"] = true, true
	}
	if without != nil {
		without(st)
	}
	return st
}

// A server whose processor would do part of the work on a 4K HDR film looks
// longer for a copy that needs none of it.
func TestToneMapsOnProcessor(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	d := Decide(info, plexWeb, allow(), Policy{})
	if !d.ToneMap {
		t.Fatalf("the film is not tone-mapped: %+v", d)
	}
	cannotTone := func(st *hardwareState) { st.feat.vaapiToneMap = func(vaapiToneKey) vaapiToneMethod { return "" } }
	for name, tc := range map[string]struct {
		card  *hardwareState
		rests bool // it has failed a moment ago
		want  bool
	}{
		"no card":                             {card: emptyHardwareState, want: true},
		"Intel or AMD":                        {card: toneCard(AccelVAAPI, nil)},
		"NVIDIA":                              {card: toneCard(AccelNVENC, nil)},
		"AMD on Windows":                      {card: toneCard(AccelAMF, nil)},
		"AMD on Windows without tone mapping": {card: toneCard(AccelAMF, func(st *hardwareState) { st.hw.AMFToneMap = "" }), want: true},
		"no tone mapping":                     {card: toneCard(AccelVAAPI, cannotTone), want: true},
		"tone mapping off":                    {card: toneCard(AccelVAAPI, func(st *hardwareState) { st.hw.NoGPUTonemap = true }), want: true},
		"AMD on Windows without scaling":      {card: toneCard(AccelAMF, func(st *hardwareState) { st.hw.AMFScale, st.hw.NoGPUScale = "", true }), want: true},
		"no 10-bit decoder": {card: toneCard(AccelVAAPI, func(st *hardwareState) {
			st.feat.decode = fakeDecodeCapabilities{allow: func(_ core.HWAccel, v *core.StreamInfo) bool { return v.BitDepth <= 8 }}
		}), want: true},
		"failed, so it rests":  {card: toneCard(AccelVAAPI, nil), rests: true, want: true},
		"the second card does": {card: toneCard(AccelVAAPI, func(st *hardwareState) { cannotTone(st); st.alternatives = []*hardwareState{toneCard(AccelNVENC, nil)} })},
	} {
		t.Run(name, func(t *testing.T) {
			m, _, _ := ledgerManager(2)
			m.state.Store(tc.card)
			if tc.rests {
				m.hwFailed = map[hardwareRoute]time.Time{routeFor(tc.card.hw): m.now().Add(time.Minute)}
			}
			if got := m.ToneMapsOnProcessor(info, d); got != tc.want {
				t.Fatalf("on the processor: %v, want %v", got, tc.want)
			}
		})
	}
}
