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

func TestS8Local(t *testing.T) {
	b, err := os.ReadFile("/home/ubuntu/migr/mg.json")
	if err != nil {
		t.Skip()
	}
	var list []models.Stream
	json.Unmarshal(b, &list)
	st := models.DefaultSettings()
	st.FFmpegPath = "/opt/mgstage/ffm/ffmpeg"
	for _, s := range list {
		if want := os.Getenv("S8ID"); (want == "" && s.ID != 8) || (want != "" && want != strconv.FormatInt(s.ID, 10)) {
			continue
		}
		in := EnabledInputs(s.Inputs)
		o := BuildOpts{Input: in[0], GPU: 0, HTTPPipe: true, FFmpegVer: 7, TTMLBurn: true, WorkDir: "/w", SubIndex: 4, SubW: 1280, SubH: 720, HLSRoot: "/h"}
		a, _, err := Build(&s, &st, o)
		if err != nil {
			t.Fatal(err)
		}
		j := strings.Join(a, " ")
		t.Log(regexp.MustCompile(`[0-9a-f]{32}`).ReplaceAllString(j, "KEY"))
		if f := os.Getenv("S8OUT"); f != "" {
			q := make([]string, len(a))
			for i, x := range a {
				q[i] = "'" + strings.ReplaceAll(x, "'", "'\\''") + "'"
			}
			os.WriteFile(f, []byte(strings.Join(q, " ")), 0600)
		}
	}
}
