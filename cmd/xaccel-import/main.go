// xaccel-import converts an Xaccel Codec database export (tab separated "@@@ table" sections,
// as written by `mysql -B` per table) into Master GPU streams, keeping stream IDs, output order,
// SRT/RTMP targets, HTTP/HLS file names, logos and subtitle burn settings.
// Streams are imported disabled; the ids Xaccel had running are written to running.txt.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gpupanel/internal/models"
	"gpupanel/internal/store"
)

type row map[string]string

func load(paths ...string) map[string][]row {
	t := map[string][]row{}
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			log.Fatal(err)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		var name string
		var hdr []string
		for sc.Scan() {
			l := sc.Text()
			if strings.HasPrefix(l, "###") {
				name = ""
				continue
			}
			if strings.HasPrefix(l, "@@@ ") {
				name, hdr = strings.TrimSpace(l[4:]), nil
				continue
			}
			if name == "" || strings.TrimSpace(l) == "" {
				continue
			}
			c := strings.Split(l, "\t")
			if hdr == nil {
				hdr = c
				continue
			}
			if len(c) < len(hdr) {
				continue // stray client output (e.g. mysql warnings), not a row
			}
			r := row{}
			for i, h := range hdr {
				if i < len(c) && c[i] != "NULL" {
					r[h] = c[i]
				}
			}
			t[name] = append(t[name], r)
		}
		f.Close()
	}
	return t
}

func num(s string) int { n, _ := strconv.Atoi(strings.TrimSpace(s)); return n }

func flt(s string) float64 { f, _ := strconv.ParseFloat(strings.TrimSpace(s), 64); return f }

func auto(s string) string {
	if s == "auto" {
		return ""
	}
	return s
}

func js(s string, v any) {
	if s != "" {
		if err := json.Unmarshal([]byte(s), v); err != nil {
			log.Fatalf("json %q: %v", s, err)
		}
	}
}

type xenc struct {
	Codec   string `json:"codec"`
	Size    string `json:"size"`
	RC      string `json:"rc"`
	Bitrate int    `json:"bitrate"`
	Maxrate int    `json:"maxrate"`
}

var vcodec = map[string]string{"copy": "copy", "h264_nvenc": "h264", "hevc_nvenc": "hevc", "libx264": "h264", "libx265": "hevc", "h264": "h264", "hevc": "hevc", "mpeg2video": "mpeg2"}
var acodec = map[string]string{"copy": "copy", "libfdk_aac": "fdk_aac", "aac": "aac", "libmp3lame": "mp3", "mp2": "mp2", "ac3": "ac3", "libopus": "opus"}

func main() {
	dir := flag.String("data", "/root/mastergpu/data", "Master GPU data dir")
	xfiles := flag.String("xfiles", "/opt/xaccel-codec/cache/file", "Xaccel logo/file dir")
	fonts := flag.String("fonts", "/opt/xaccel-codec/lib/assets/fonts", "Xaccel font dir")
	adv := flag.Int("subtitle-advance", 5, "DASH subtitle_advance for burned subtitles")
	dry := flag.Bool("dry", false, "print JSON, do not write")
	flag.Parse()
	t := load(flag.Args()...)
	if len(t["stream_config"]) == 0 {
		log.Fatal("no stream_config section")
	}
	proxies := map[string]string{}
	for _, p := range t["proxy"] {
		u := &url.URL{Scheme: p["type"], Host: p["host"] + ":" + p["port"]}
		if p["username"] != "" {
			u.User = url.UserPassword(p["username"], p["password"])
		}
		proxies[p["id"]] = u.String()
	}
	status := map[string]string{}
	for _, r := range t["stream"] {
		status[r["id"]] = r["status"]
	}
	outs := map[string][]row{}
	for _, o := range t["stream_output_config"] {
		outs[o["stream_id"]] = append(outs[o["stream_id"]], o)
	}
	for k := range outs {
		sort.Slice(outs[k], func(i, j int) bool { return num(outs[k][i]["id"]) < num(outs[k][j]["id"]) })
	}
	var st *store.Store
	if !*dry {
		var err error
		if st, err = store.Open(*dir); err != nil {
			log.Fatal(err)
		}
	}
	filesDir := filepath.Join(*dir, "files")
	logos := map[string]bool{}
	var running []string
	var list []models.Stream
	for _, r := range t["stream_config"] {
		sid := r["stream_id"]
		s := models.Stream{ID: int64(num(sid)), Name: r["name"], GPU: -1, DailyStart: -1, DailyEnd: -1, Type: "linear"}
		js(r["input_urls"], &s.Inputs)
		s.InputIndex = num(r["input_index"])
		s.UserAgent = r["user_agent"]
		s.Referer = r["referer"]
		var hs []string
		js(r["headers"], &hs)
		s.Headers = strings.Join(hs, "\r\n")
		var px []int
		js(r["proxy"], &px)
		if r["http_proxy"] != "" {
			s.Proxy = r["http_proxy"]
		} else if len(px) > 0 {
			s.Proxy = proxies[strconv.Itoa(px[0])]
		}
		js(r["fflags"], &s.FFlags)
		s.OnDemand = r["on_demand"] == "yes"
		s.RateEmu = r["rate_emulation"] == "yes"
		var rs struct{ Hours, Minutes, Weekdays []int }
		js(r["restart"], &rs)
		s.Restart = models.Restart{Enabled: len(rs.Hours)+len(rs.Minutes)+len(rs.Weekdays) > 0, Hours: rs.Hours, Minutes: rs.Minutes, Weekdays: rs.Weekdays}
		s.Order = num(r["export_order"])
		nv, na := mapTC(r, sid, &s, filesDir, logos, *fonts, *adv)
		for _, o := range outs[sid] {
			x := models.Output{URL: o["url"]}
			var vi, ai []int
			js(o["video_encoders"], &vi)
			js(o["audio_encoders"], &ai)
			if len(vi) > 0 && nv > 1 {
				x.Video = vi
			}
			if len(ai) > 0 && na > 1 {
				x.Audio = ai
			}
			switch o["protocol"] {
			case "srt":
				x.Type = "srt"
			case "rtmp-push":
				x.Type = "rtmp_push"
			case "http":
				x.Type, x.URL = "http", ""
				x.File = strings.TrimSuffix(o["filename"], ".ts")
			case "hls":
				x.Type, x.URL = "hls", ""
				x.File = strings.TrimSuffix(o["filename"], ".m3u8")
				x.HLSTime, x.HLSList = num(o["time"]), num(o["list_size"])
			default:
				log.Fatalf("stream %s: output protocol %q", sid, o["protocol"])
			}
			s.Outputs = append(s.Outputs, x)
		}
		if st := status[sid]; st == "running" || st == "restarting" {
			running = append(running, sid)
		}
		s.Note = "xaccel:" + status[sid]
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	var profiles []models.Profile
	for _, r := range t["stream_profile"] {
		ps := models.Stream{GPU: -1}
		mapTC(r, "profile "+r["id"], &ps, filesDir, logos, *fonts, *adv)
		pr := models.Profile{ID: int64(num(r["id"])), Name: strings.TrimSpace(r["name"]), Transcode: ps.Transcode}
		if ps.GPU >= 0 {
			g := ps.GPU
			pr.GPU = &g
		}
		profiles = append(profiles, pr)
	}
	sort.Slice(profiles, func(i, j int) bool { return profiles[i].ID < profiles[j].ID })
	if *dry {
		b, _ := json.MarshalIndent(list, "", " ")
		os.Stdout.Write(b)
		return
	}
	os.MkdirAll(filesDir, 0o755)
	for f := range logos {
		b, err := os.ReadFile(filepath.Join(*xfiles, f))
		if err != nil {
			log.Printf("warning: logo %q missing (%v), skipping", f, err)
			continue
		}
		if err := os.WriteFile(filepath.Join(filesDir, f), b, 0o644); err != nil {
			log.Fatal(err)
		}
	}
	for _, p := range profiles {
		if err := st.Put(models.KProfile, p.ID, p); err != nil {
			log.Fatal(err)
		}
	}
	for _, s := range list {
		if err := st.Put(models.KStream, s.ID, s); err != nil {
			log.Fatal(err)
		}
	}
	sort.Slice(running, func(i, j int) bool { return num(running[i]) < num(running[j]) })
	os.WriteFile(filepath.Join(*dir, "xaccel-running.txt"), []byte(strings.Join(running, "\n")+"\n"), 0o600)
	fmt.Printf("imported %d profiles, %d streams (%d were running), %d logos\n", len(profiles), len(list), len(running), len(logos))
}

// mapTC maps Xaccel's transcode columns (shared by stream_config and stream_profile) onto s.
func mapTC(r row, sid string, s *models.Stream, filesDir string, logos map[string]bool, fonts string, adv int) (nv, na int) {
	tc := &s.Transcode
	if r["hwaccel_method"] != "" {
		tc.HWAccel = r["hwaccel_method"]
		s.GPU = num(r["hwaccel_device"])
	}
	tc.VideoMap, tc.VideoSync = r["video_map"], auto(r["video_sync"])
	var ve []xenc
	js(r["video_encoders"], &ve)
	for _, e := range ve {
		c, ok := vcodec[e.Codec]
		if !ok {
			log.Fatalf("stream %s: video codec %q", sid, e.Codec)
		}
		v := models.VideoEnc{Codec: c, Size: e.Size, RC: e.RC, Bitrate: e.Bitrate, Maxrate: e.Maxrate}
		if strings.HasPrefix(e.Codec, "lib") {
			v.Device = "cpu"
		}
		tc.VideoEncoders = append(tc.VideoEncoders, v)
	}
	tc.Preset, tc.Profile, tc.Level = r["video_preset"], auto(r["video_profile"]), auto(r["video_level"])
	tc.FrameRate, tc.PixFmt, tc.DAR = auto(r["frame_rate"]), auto(r["pixel_format"]), auto(r["display_aspect_ratio"])
	tc.GOP = num(r["keyframe_interval"])
	tc.Deinterlace = r["deinterlace"] == "yes"
	if f := r["overlay_filename"]; f != "" {
		logos[f] = true
		tc.OverlayFile = filepath.Join(filesDir, f)
		tc.OverlayX, tc.OverlayY = r["overlay_x"], r["overlay_y"]
		tc.OverlayOpacity = flt(r["overlay_opacity"])
	}
	if r["drawtext_text"] != "" {
		tc.Text = r["drawtext_text"]
		tc.TextX, tc.TextY = r["drawtext_x"], r["drawtext_y"]
		tc.TextSize = num(r["drawtext_fontsize"])
		tc.TextColor = r["drawtext_fontcolor"]
		tc.TextAlpha = flt(r["drawtext_opacity"])
	}
	if r["delogo_w"] != "" {
		tc.DelogoX, tc.DelogoY = num(r["delogo_x"]), num(r["delogo_y"])
		tc.DelogoW, tc.DelogoH = num(r["delogo_w"]), num(r["delogo_h"])
	}
	if r["cvdelogo_filenames"] != "" && r["cvdelogo_filenames"] != "[]" {
		log.Printf("warning: stream %s: cvdelogo_filenames skipped", sid)
	}
	tc.AudioMap = r["audio_map"]
	var ae []xenc
	js(r["audio_encoders"], &ae)
	for _, e := range ae {
		c, ok := acodec[e.Codec]
		if !ok {
			log.Fatalf("stream %s: audio codec %q", sid, e.Codec)
		}
		a := models.AudioEnc{Codec: c}
		if c != "copy" {
			a.Bitrate = e.Bitrate
		}
		tc.AudioEncoders = append(tc.AudioEncoders, a)
	}
	if len(tc.AudioEncoders) > 0 && tc.AudioEncoders[0].Codec != "copy" {
		tc.AudioChannels, tc.AudioRate = num(r["audio_channels"]), num(r["audio_sample_rate"])
		if v := flt(r["audio_volume"]); v != 0 && v != 1 {
			tc.AudioVolume = v
		}
	}
	tc.SubMap = r["subtitle_map"]
	switch r["subtitle_codec"] {
	case "", "copy":
		if tc.SubMap != "" {
			tc.SubMode = "copy"
		}
	case "overlay", "overlay_ttml":
		tc.SubMode = "burn"
		tc.SubAdvance = adv
		if f := r["subtitle_font"]; f != "" {
			tc.SubFont = filepath.Join(fonts, f)
		}
		tc.SubFontSize = num(r["subtitle_fontsize"])
	default:
		log.Fatalf("stream %s: subtitle codec %q", sid, r["subtitle_codec"])
	}
	tc.ColorRange, tc.ColorSpace, tc.ColorPrim, tc.ColorTRC = auto(r["color_range"]), auto(r["colorspace"]), auto(r["color_primaries"]), auto(r["color_trc"])
	tc.PIDMap, tc.ServiceName, tc.ServiceProv = r["pid_map"], r["service_name"], r["service_provider"]
	return len(ve), len(ae)
}
