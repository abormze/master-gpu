package engine

import (
	"strings"
	"testing"

	"gpupanel/internal/models"
)

func TestXAccelBurnAndKey(t *testing.T) {
	s := &models.Stream{ID: 8, Inputs: []string{"http://x/y/second.mpd?decryption_key=aa:bb"},
		Transcode: models.Transcode{HWAccel: "full", VideoMap: "0:1", AudioMap: "0:2", Deinterlace: true,
			VideoEncoders: []models.VideoEnc{{Codec: "h264", Size: "1280x720", Bitrate: 3000}},
			SubMode:       "burn", SubMap: "s:0?", SubFont: "/f/Arial.ttf", SubFontSize: 36, SubAdvance: 5,
			OverlayFile: "/l/skype.png", OverlayX: "5", OverlayY: "0"},
		Outputs: []models.Output{{Type: "srt", URL: "srt://1.2.3.4:10066"}}}
	st := models.DefaultSettings()
	o := BuildOpts{Input: s.Inputs[0], GPU: 0, XAccel: true, WorkDir: "/w", SubIndex: 4, SubW: 1280, SubH: 720, FFmpegVer: 6}
	a, _, err := Build(s, &st, o)
	if err != nil {
		t.Fatal(err)
	}
	j := strings.Join(a, " ")
	for _, w := range []string{"-dynamic_url /w/dynamic_url", "-decryption_key aa:bb", "-subtitle_advance 5", "-font /f/Arial.ttf", "-fontsize 36", "-i http://x/y/second.mpd ",
		"[0:4]hwupload=extra_hw_frames=1,scale_cuda=w=1280:h=720[sub]", "overlay_cuda=x=5:y=0", "[sub]overlay_cuda[vsub]", "scale_npp=format=yuv420p", `srt\://1.2.3.4\:10066`} {
		if !strings.Contains(j, w) {
			t.Errorf("missing %q in %s", w, j)
		}
	}
	if strings.Contains(j, "hwdownload") || strings.Contains(j, "aa:bb@") {
		t.Errorf("unexpected: %s", j)
	}
	o.SubIndex = -1
	a, _, _ = Build(s, &st, o)
	j = strings.Join(a, " ")
	if strings.Contains(j, "[sub]") || strings.Contains(j, "subtitle_advance") || !strings.Contains(j, "overlay_cuda=x=5:y=0") {
		t.Errorf("no-sub source: %s", j)
	}
}

func TestPickBurn(t *testing.T) {
	l := []probedStream{{0, "video", "", 640, 360}, {1, "video", "", 1280, 720}, {2, "audio", "eng", 0, 0}, {4, "subtitle", "heb", 0, 0}, {5, "subtitle", "rus", 0, 0}}
	if i, w, h := pickBurn(l, "s:0?", "0:1"); i != 4 || w != 1280 || h != 720 {
		t.Fatal(i, w, h)
	}
	if i, _, _ := pickBurn(l, "0:s:m:language:rus?", "0:1"); i != 5 {
		t.Fatal(i)
	}
	if i, _, _ := pickBurn(l[:3], "s:0?", "0:1"); i != -1 {
		t.Fatal(i)
	}
}
