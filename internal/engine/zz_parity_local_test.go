package engine

import (
	"encoding/json"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"gpupanel/internal/models"
)

func TestParityLocal(t *testing.T) {
	b, err := os.ReadFile("/home/ubuntu/migr/mg.json")
	if err != nil {
		t.Skip()
	}
	var list []models.Stream
	json.Unmarshal(b, &list)
	cm := map[string]string{}
	raw, _ := os.ReadFile("/home/ubuntu/migr/cmds.txt")
	idre := regexp.MustCompile(`cache/stream/(\d+)/`)
	for _, l := range strings.Split(string(raw), "\n") {
		if m := idre.FindStringSubmatch(l); m != nil {
			cm[m[1]] = l
		}
	}
	st := models.DefaultSettings()
	st.FFmpegPath = "/opt/xaccel-codec/bin/ffmpeg"
	out, _ := os.Create("/home/ubuntu/migr/parity.txt")
	defer out.Close()
	subre := regexp.MustCompile(`\[0:(\d+)\]hwupload=extra_hw_frames=1,scale_cuda=w=(\d+):h=(\d+)`)
	for _, s := range list {
		x := cm[strconv.FormatInt(s.ID, 10)]
		if x == "" {
			continue
		}
		in := EnabledInputs(s.Inputs)
		o := BuildOpts{Input: in[0], GPU: s.GPU, HTTPPipe: true, FFmpegVer: 6, XAccel: true, WorkDir: "/w", SubIndex: -1, HLSRoot: "/h"}
		if m := subre.FindStringSubmatch(x); m != nil {
			o.SubIndex, _ = strconv.Atoi(m[1])
			o.SubW, _ = strconv.Atoi(m[2])
			o.SubH, _ = strconv.Atoi(m[3])
		}
		ss := s
		a, _, err := Build(&ss, &st, o)
		if err != nil {
			t.Errorf("%d: %v", s.ID, err)
			continue
		}
		out.WriteString("### " + strconv.FormatInt(s.ID, 10) + " " + s.Name + "\nX " + x + "\nM " + strings.Join(a, " ") + "\n")
	}
}
