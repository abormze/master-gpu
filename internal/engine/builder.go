package engine

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"gpupanel/internal/models"
)

// BuildOpts carries the runtime decisions the manager made before building.
type BuildOpts struct {
	Input      string   // effective input URL (may be a local relay / FIFO)
	Inputs2    []string // extra inputs (DRM audio/subtitle FIFOs)
	InputKeys  []string // per-input decryption key (hex) for CENC fMP4
	GPU        int      // -1 cpu
	HLSRoot    string   // HLSDir/<id>
	HTTPPipe   bool     // send an MPEG-TS copy to fd 3 for HTTP/relay clients
	Proxy      string   // http proxy for ffmpeg (local relay)
	Gateway    string   // host of the protocol gateway (mediamtx) for served rtmp/rtsp/srt
	FFmpegVer  int      // major version
	CENC       bool     // inputs are CENC DASH manifests (dash demuxer key option)
	AudioInput int      // input index that supplies audio (DRM with separate audio key)
	CopyTS     bool     // keep source timestamps (separate DRM track inputs share one timeline)
	VAAPI      string   // AMD/Intel render node; used for "vaapi" and for NVIDIA modes when no NVIDIA GPU is assigned
	TTMLBurn   bool     // FFmpeg renders TTML/DVB subtitles to bitmaps (Master GPU build): GPU burn via sub2video
	XAccel     bool     // FFmpeg is the Xaccel build (DASH -decryption_key/-subtitle_advance, overlay_cuda, scale_npp)
	WorkDir    string   // per-run scratch dir (Xaccel DASH -dynamic_url)
	SubIndex   int      // absolute input stream index of the subtitle to burn on the GPU (-1 none, 0 unknown => no burn)
	SubW, SubH int      // size burned subtitles are scaled to (the main video size)
	EdgeOrigin string   // redirecting DASH manifest the input was pinned from (Master GPU build re-picks an edge on failures)
}

// SplitInputKey moves an Xaccel style "?decryption_key=KID:KEY" from the URL into its own value.
func SplitInputKey(in string) (string, string) {
	i := strings.Index(in, "decryption_key=")
	if i <= 0 || (in[i-1] != '?' && in[i-1] != '&') {
		return in, ""
	}
	key := in[i+len("decryption_key="):]
	rest := ""
	if j := strings.IndexByte(key, '&'); j >= 0 {
		key, rest = key[:j], key[j+1:]
	}
	base := in[:i-1]
	if rest != "" {
		if strings.Contains(base, "?") {
			base += "&" + rest
		} else {
			base += "?" + rest
		}
	}
	return base, key
}

// gpuBurn: burn subtitles / logo with overlay_cuda on GPU frames (Xaccel FFmpeg), no download to system memory.
// cencKeys turns "kid:key[,kid:key]" into the dash demuxer's "kid=key[,kid=key]".
func cencKeys(k string) string {
	var out []string
	for _, p := range strings.Split(k, ",") {
		kid, key, _ := strings.Cut(strings.TrimSpace(p), ":")
		out = append(out, strings.ReplaceAll(kid, "-", "")+"="+key)
	}
	return strings.Join(out, ",")
}

func gpuScale(o BuildOpts) string {
	if o.XAccel {
		return "scale_npp"
	}
	return "scale_cuda"
}

func gpuBurn(t *models.Transcode, o BuildOpts, fullHW bool) bool {
	return fullHW && (o.XAccel || o.TTMLBurn) && t.Text == "" && t.DelogoW == 0 && t.SubMode != "burn_file"
}

func useVAAPI(t *models.Transcode, o BuildOpts) bool {
	if o.VAAPI == "" || isCopy(t) {
		return false
	}
	switch t.HWAccel {
	case "vaapi":
		return true
	case "full", "partial", "encode", "nvenc":
		return o.GPU < 0
	}
	return false
}

func isCopy(t *models.Transcode) bool {
	if len(t.VideoEncoders) == 0 {
		return true
	}
	for _, v := range t.VideoEncoders {
		if v.Codec != "copy" {
			return false
		}
	}
	return true
}

func isHEVC(c string) bool { return c == "hevc" || c == "h265" }

func encName(codec, hw string) string {
	nv := hw == "full" || hw == "partial" || hw == "encode" || hw == "nvenc"
	qsv := hw == "qsv"
	va := hw == "vaapi"
	switch codec {
	case "hevc", "h265":
		if nv {
			return "hevc_nvenc"
		} else if va {
			return "hevc_vaapi"
		} else if qsv {
			return "hevc_qsv"
		}
		return "libx265"
	case "av1":
		if nv {
			return "av1_nvenc"
		} else if va {
			return "av1_vaapi"
		} else if qsv {
			return "av1_qsv"
		}
		return "libsvtav1"
	case "mpeg2":
		if va {
			return "mpeg2_vaapi"
		}
		if qsv {
			return "mpeg2_qsv"
		}
		return "mpeg2video"
	case "copy":
		return "copy"
	default:
		if nv {
			return "h264_nvenc"
		} else if va {
			return "h264_vaapi"
		} else if qsv {
			return "h264_qsv"
		}
		return "libx264"
	}
}

func audioEnc(c string) string {
	switch c {
	case "fdk_aac":
		return "libfdk_aac"
	case "mp3":
		return "libmp3lame"
	case "opus":
		return "libopus"
	case "", "aac":
		return "aac"
	}
	return c
}

func inputArgs(s *models.Stream, o BuildOpts, st *models.Settings) []string {
	a := []string{"-hide_banner", "-nostdin", "-loglevel", "level+info", "-nostats", "-progress", "pipe:1", "-stats_period", "2"}
	if o.CopyTS {
		a = append(a, "-copyts")
	}
	in := o.Input
	u, _ := url.Parse(in)
	scheme := ""
	if u != nil {
		scheme = strings.ToLower(u.Scheme)
	}
	// DRM segment tracks arrive one whole segment at a time: read them at real
	// time so the output stays smooth instead of bursting per segment
	re := s.RateEmu || scheme == "" || scheme == "file" || o.CopyTS
	if re {
		a = append(a, "-re")
	}
	ff := "+genpts+discardcorrupt"
	if len(s.FFlags) > 0 {
		ff = "+" + strings.Join(s.FFlags, "+")
	}
	if s.Transcode.LowLatency {
		ff += "+nobuffer"
		a = append(a, "-flags", "low_delay")
	}
	a = append(a, "-fflags", ff)
	if s.ProbeSize > 0 {
		a = append(a, "-probesize", strconv.Itoa(s.ProbeSize))
	}
	if s.Analyze > 0 {
		a = append(a, "-analyzeduration", strconv.Itoa(s.Analyze))
	}
	switch scheme {
	case "http", "https":
		ua := s.UserAgent
		if ua == "" {
			ua = st.UserAgent
		}
		if ua != "" {
			a = append(a, "-user_agent", ua)
		}
		h := strings.TrimSpace(s.Headers)
		if s.Referer != "" {
			h = "Referer: " + s.Referer + "\r\n" + h
		}
		if h != "" {
			h = strings.ReplaceAll(strings.ReplaceAll(h, "\r\n", "\n"), "\n", "\r\n")
			if !strings.HasSuffix(h, "\r\n") {
				h += "\r\n"
			}
			a = append(a, "-headers", h)
		}
		if o.Proxy != "" {
			a = append(a, "-http_proxy", o.Proxy)
		}
		a = append(a, "-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "4", "-rw_timeout", strconv.Itoa(st.StreamTimeout*1000000))
	case "rtsp", "rtsps":
		if s.RTSPTCP {
			a = append(a, "-rtsp_transport", "tcp")
		}
		a = append(a, "-timeout", strconv.Itoa(st.StreamTimeout*1000000))
	case "rtmp", "rtmps":
		a = append(a, "-rw_timeout", strconv.Itoa(st.StreamTimeout*1000000))
	case "srt":
		if !strings.Contains(in, "timeout=") {
			sep := "?"
			if strings.Contains(in, "?") {
				sep = "&"
			}
			in += sep + "timeout=" + strconv.Itoa(st.StreamTimeout*1000000)
		}
	case "udp", "rtp":
		if !strings.Contains(in, "fifo_size") {
			sep := "?"
			if strings.Contains(in, "?") {
				sep = "&"
			}
			in += sep + "fifo_size=1000000&overrun_nonfatal=1&timeout=" + strconv.Itoa(st.StreamTimeout*1000000)
		}
	case "", "file":
		if s.LoopFile {
			a = append(a, "-stream_loop", "-1")
		}
	}
	t := &s.Transcode
	fullIn := !isCopy(t) && o.GPU >= 0 && t.HWAccel == "full" && !needsSoftFilter(t, o, true)
	if fullIn {
		a = append(a, "-hwaccel", "cuda", "-hwaccel_output_format", "cuda", "-hwaccel_device", strconv.Itoa(o.GPU), "-extra_hw_frames", "4", "-threads:v", "1")
	} else if !isCopy(t) && o.GPU >= 0 && t.HWAccel == "full" {
		// Soft filter (overlay/drawtext/delogo): decode on GPU to system RAM (avoids hwdownload
		// context-change crashes on live TS), then upload once to CUDA for scale_cuda + NVENC.
		a = append(a, "-init_hw_device", "cuda=cu:"+strconv.Itoa(o.GPU), "-filter_hw_device", "cu", "-hwaccel", "cuda", "-hwaccel_device", strconv.Itoa(o.GPU))
	} else if !isCopy(t) && o.GPU >= 0 && t.HWAccel == "partial" {
		a = append(a, "-hwaccel", "cuda", "-hwaccel_device", strconv.Itoa(o.GPU))
	} else if useVAAPI(t, o) {
		a = append(a, "-init_hw_device", "vaapi=va:"+o.VAAPI, "-filter_hw_device", "va", "-hwaccel", "vaapi", "-hwaccel_device", "va", "-hwaccel_output_format", "vaapi")
	} else if !isCopy(t) && t.HWAccel == "qsv" {
		a = append(a, "-hwaccel", "qsv", "-hwaccel_output_format", "qsv")
	}
	keyOpt := "-decryption_key"
	if o.CENC {
		keyOpt = "-cenc_decryption_key"
	}
	if len(o.InputKeys) > 0 && o.InputKeys[0] != "" {
		a = append(a, keyOpt, o.InputKeys[0])
	} else if base, key := SplitInputKey(in); key != "" {
		in = base
		if o.XAccel && o.WorkDir != "" {
			a = append(a, "-dynamic_url", filepath.Join(o.WorkDir, "dynamic_url"))
		}
		if o.XAccel || o.FFmpegVer < 7 {
			a = append(a, "-decryption_key", key)
		} else if strings.Count(key, ":") == 1 && !strings.Contains(key, ",") {
			a = append(a, "-cenc_decryption_key", key[strings.Index(key, ":")+1:])
		} else if strings.Contains(key, ":") {
			a = append(a, "-cenc_decryption_keys", cencKeys(key))
		} else {
			a = append(a, "-cenc_decryption_key", key)
		}
	}
	if t.SubMode == "burn" && o.SubIndex > 0 && gpuBurn(t, o, !isCopy(t) && o.GPU >= 0 && t.HWAccel == "full") {
		a = append(a, "-subtitle_advance", strconv.Itoa(max(t.SubAdvance, 0)))
		if t.SubFont != "" {
			a = append(a, "-font", t.SubFont)
		}
		if t.SubFontSize > 0 {
			a = append(a, "-fontsize", strconv.Itoa(t.SubFontSize))
		}
	}
	if o.EdgeOrigin != "" && o.TTMLBurn {
		a = append(a, "-edge_origin", o.EdgeOrigin)
	}
	a = append(append(a, inputQueue(o.FFmpegVer)...), "-i", in)
	for i, x := range o.Inputs2 {
		if i+1 < len(o.InputKeys) && o.InputKeys[i+1] != "" {
			a = append(a, keyOpt, o.InputKeys[i+1])
		}
		if o.CopyTS {
			a = append(a, "-re")
		}
		a = append(append(a, inputQueue(o.FFmpegVer)...), "-i", x)
	}
	return a
}

// mapList splits a comma separated map ("a:0, a:1", "m:language:eng") into
// -map values; the special entry "-cc" asks to strip closed captions.
func mapList(m, kind string) (specs []string, noCC bool) {
	for _, x := range strings.Split(m, ",") {
		switch x = strings.TrimSpace(x); x {
		case "":
		case "-cc":
			noCC = true
		default:
			specs = append(specs, mapSpec(x, kind))
		}
	}
	if len(specs) == 0 {
		specs = []string{mapSpec("", kind)}
	}
	return
}

// mapSpec turns a user map like "0:v:0", "v:0", "#0x100", "p:1" into an ffmpeg -map value.
func mapSpec(m, kind string) string {
	m = strings.TrimSpace(m)
	if m == "" {
		return "0:" + kind + ":0?"
	}
	if strings.HasPrefix(m, "#") {
		return "0:" + m
	}
	if strings.HasPrefix(m, "p:") {
		if strings.Count(m, ":") >= 2 {
			return "0:" + m
		}
		return "0:" + m + ":" + kind
	}
	if strings.HasPrefix(m, "i:") {
		return "0:" + m
	}
	if strings.HasPrefix(m, "m:") {
		return "0:" + kind + ":" + m
	}
	if !strings.Contains(m, ":") || strings.HasPrefix(m, kind+":") {
		if _, err := strconv.Atoi(m); err == nil {
			return "0:" + m
		}
		return "0:" + m
	}
	return m
}

func needsSoftFilter(t *models.Transcode, o BuildOpts, fullHW bool) bool {
	if gpuBurn(t, o, fullHW) {
		return false
	}
	return t.OverlayFile != "" || t.Text != "" || t.DelogoW > 0 || t.SubMode == "burn" || t.SubMode == "burn_file"
}

// Build returns ffmpeg arguments and the list of HLS variant directories (for master playlists).
func Build(s *models.Stream, st *models.Settings, o BuildOpts) ([]string, []Variant, error) {
	t := &s.Transcode
	a := inputArgs(s, o, st)
	copyMode := isCopy(t)
	nv := o.GPU >= 0 && (t.HWAccel == "full" || t.HWAccel == "partial" || t.HWAccel == "encode" || t.HWAccel == "nvenc")
	fullHW := nv && t.HWAccel == "full"
	hwIn := fullHW && !needsSoftFilter(t, o, fullHW)
	va := !copyMode && useVAAPI(t, o)
	venc := t.VideoEncoders
	if len(venc) == 0 {
		venc = []models.VideoEnc{{Codec: "copy"}}
	}
	aenc := t.AudioEncoders
	if len(aenc) == 0 {
		aenc = []models.AudioEnc{{Codec: "copy"}}
	}
	vmaps, _ := mapList(t.VideoMap, "v")
	vmap := vmaps[0]
	amaps, _ := mapList(t.AudioMap, "a")
	for i, am := range amaps {
		if o.AudioInput > 0 && strings.HasPrefix(am, "0:") {
			amaps[i] = strconv.Itoa(o.AudioInput) + am[1:]
		}
	}
	smaps, subNoCC := mapList(t.SubMap, "s")
	if strings.TrimSpace(t.SubMap) == "" || strings.TrimSpace(t.SubMap) == "-cc" {
		smaps = nil
	}

	// ---- video filter graph
	var vlabels []string
	if !copyMode {
		var chain []string
		src := "[" + strings.TrimSuffix(vmap, "?") + "]"
		if hwIn {
			if t.Deinterlace {
				chain = append(chain, "yadif_cuda=0:-1:1")
			}
		} else if t.Deinterlace {
			chain = append(chain, "yadif=0:-1:1")
		}
		if t.FrameRate != "" && !fullHW {
			chain = append(chain, "fps="+t.FrameRate)
		}
		gb := gpuBurn(t, o, fullHW)
		burn := t.SubMode == "burn" && !(gb && o.SubIndex <= 0)
		soft := t.OverlayFile != "" || t.Text != "" || t.DelogoW > 0 || burn || t.SubMode == "burn_file"
		if gb {
			soft = false
		}
		if soft && hwIn {
			chain = append(chain, "hwdownload", "format=nv12")
		}
		if t.DelogoW > 0 {
			chain = append(chain, fmt.Sprintf("delogo=x=%d:y=%d:w=%d:h=%d", t.DelogoX, t.DelogoY, t.DelogoW, t.DelogoH))
		}
		if t.SubMode == "burn_file" && t.SubFile != "" {
			fs := ""
			if t.SubFontSize > 0 {
				fs = fmt.Sprintf(":force_style='FontSize=%d'", t.SubFontSize)
			}
			chain = append(chain, "subtitles="+escFilter(t.SubFile)+fs)
		}
		if t.Text != "" {
			size := t.TextSize
			if size == 0 {
				size = 28
			}
			col := t.TextColor
			if col == "" {
				col = "white"
			}
			x, y := def(t.TextX, "w-tw-20"), def(t.TextY, "20")
			if t.TextScroll {
				x = "w-mod(t*120\\,w+tw)"
			}
			alpha := t.TextAlpha
			if alpha == 0 {
				alpha = 1
			}
			chain = append(chain, fmt.Sprintf("drawtext=text='%s':fontsize=%d:fontcolor=%s@%.2f:x=%s:y=%s:box=1:boxcolor=black@0.35:boxborderw=6", escText(t.Text), size, col, alpha, x, y))
		}
		if va && (len(chain) > 0 || t.OverlayFile != "" || t.SubMode == "burn") {
			chain = append([]string{"hwdownload", "format=nv12"}, chain...)
		}
		pre := src
		var g []string
		preScaled := false
		if len(chain) > 0 {
			g = append(g, pre+strings.Join(chain, ",")+"[vpre]")
			pre = "[vpre]"
		}
		if gb && (t.OverlayFile != "" || burn) {
			// FFmpeg 7 filters reject CUDA frames coming out of overlay_cuda, so without
			// Xaccel the single output size is applied before the overlays.
			first := gpuScale(o) + "=format=yuv420p"
			if !o.XAccel && len(venc) == 1 && venc[0].Size != "" && venc[0].Codec != "copy" {
				pw, ph := splitSize(venc[0].Size)
				first = fmt.Sprintf("scale_cuda=%s:%s:format=yuv420p", pw, ph)
				preScaled = true
			}
			g = append(g, pre+first+"[vyuv]")
			pre = "[vyuv]"
			if t.OverlayFile != "" {
				lg := "movie=filename=" + escFilter(t.OverlayFile)
				if op := t.OverlayOpacity; op > 0 && op < 1 {
					lg += fmt.Sprintf(",format=rgba,colorchannelmixer=aa=%.2f", op)
				}
				if t.OverlayScale > 0 {
					lg += fmt.Sprintf(",scale=%d:-1", t.OverlayScale)
				}
				g = append(g, lg+",format=pix_fmts=yuva420p,hwupload=extra_hw_frames=1[logo]")
				g = append(g, fmt.Sprintf("%s[logo]overlay_cuda=x=%s:y=%s[vov]", pre, def(t.OverlayX, "0"), def(t.OverlayY, "0")))
				pre = "[vov]"
			}
			if burn {
				w, h := o.SubW, o.SubH
				if w <= 0 || h <= 0 || preScaled {
					w, h = 1280, 720
					if len(venc) > 0 && venc[0].Size != "" {
						ws, hs := splitSize(venc[0].Size)
						w, _ = strconv.Atoi(ws)
						h, _ = strconv.Atoi(hs)
					}
				}
				if o.XAccel {
					g = append(g, fmt.Sprintf("[0:%d]hwupload=extra_hw_frames=1,scale_cuda=w=%d:h=%d[sub]", o.SubIndex, w, h))
				} else {
					g = append(g, fmt.Sprintf("[0:%d]scale=%d:%d,format=yuva420p,hwupload=extra_hw_frames=1[sub]", o.SubIndex, w, h))
				}
				g = append(g, pre+"[sub]overlay_cuda[vsub]")
				pre = "[vsub]"
			}
			if o.XAccel {
				g = append(g, pre+"scale_npp=format=nv12[vgpu]")
				pre = "[vgpu]"
			}
		} else if t.OverlayFile != "" {
			op := t.OverlayOpacity
			if op == 0 {
				op = 1
			}
			lg := fmt.Sprintf("movie=%s,format=rgba,colorchannelmixer=aa=%.2f", escFilter(t.OverlayFile), op)
			if t.OverlayScale > 0 {
				lg += fmt.Sprintf(",scale=%d:-1", t.OverlayScale)
			}
			g = append(g, lg+"[logo]")
			g = append(g, fmt.Sprintf("%s[logo]overlay=%s:%s[vov]", pre, def(t.OverlayX, "W-w-20"), def(t.OverlayY, "20")))
			pre = "[vov]"
		}
		if burn && !gb {
			sm := "0:s:0"
			if len(smaps) > 0 {
				sm = smaps[0]
			}
			g = append(g, fmt.Sprintf("%s[%s]overlay=eof_action=pass[vsub]", pre, strings.TrimSuffix(sm, "?")))
			pre = "[vsub]"
		}
		uploadBack := soft && fullHW
		allGPU := true
		for _, v := range venc {
			if nv && v.Device == "cpu" {
				allGPU = false
				break
			}
		}
		if uploadBack && allGPU {
			g = append(g, pre+"format=nv12,hwupload_cuda[vgpu]")
			pre = "[vgpu]"
			uploadBack = false
		}
		n := len(venc)
		if n > 1 {
			outs := ""
			for i := 0; i < n; i++ {
				outs += fmt.Sprintf("[vs%d]", i)
			}
			split := "split"
			if fullHW && !uploadBack {
				split = "split" // cuda frames can be split as references
			}
			g = append(g, fmt.Sprintf("%s%s=%d%s", pre, split, n, outs))
		}
		for i, v := range venc {
			in := pre
			if n > 1 {
				in = fmt.Sprintf("[vs%d]", i)
			}
			var f []string
			if va {
				f = append(f, "format=nv12|vaapi", "hwupload")
			}
			cpuE := nv && v.Device == "cpu"
			if uploadBack && !cpuE {
				f = append(f, "hwupload_cuda")
			}
			if v.FPS != "" && v.Codec != "copy" {
				f = append(f, "fps="+v.FPS)
			}
			if v.Size != "" && v.Codec != "copy" && !preScaled {
				w, h := splitSize(v.Size)
				switch {
				case fullHW && !(cpuE && uploadBack):
					f = append(f, fmt.Sprintf("scale_cuda=%s:%s", w, h))
				case va:
					f = append(f, fmt.Sprintf("scale_vaapi=w=%s:h=%s", w, h))
				case t.HWAccel == "qsv":
					f = append(f, fmt.Sprintf("scale_qsv=w=%s:h=%s", w, h))
				default:
					f = append(f, fmt.Sprintf("scale=%s:%s:flags=bicubic", w, h))
				}
			}
			if cpuE && fullHW && !uploadBack {
				f = append(f, "hwdownload", "format=nv12")
			}
			if t.PixFmt != "" && !fullHW && !va && t.HWAccel != "qsv" {
				f = append(f, "format="+t.PixFmt)
			}
			if t.DAR != "" {
				f = append(f, "setdar="+t.DAR)
			}
			if len(f) == 0 {
				f = append(f, "null")
			}
			lab := fmt.Sprintf("[v%d]", i)
			g = append(g, in+strings.Join(f, ",")+lab)
			vlabels = append(vlabels, lab)
		}
		a = append(a, "-filter_complex", strings.Join(g, ";"))
	}

	// ---- maps + codecs (one global set of encoded streams; outputs select from them)
	for i, v := range venc {
		if copyMode {
			a = append(a, "-map", vmap)
		} else {
			a = append(a, "-map", vlabels[i])
		}
		vi := strconv.Itoa(i)
		vnv := nv && v.Device != "cpu"
		hw := t.HWAccel
		if vnv {
			hw = "nvenc"
		} else if nv {
			hw = "none"
		} else if va {
			hw = "vaapi"
		}
		name := encName(v.Codec, hw)
		if copyMode || v.Codec == "copy" {
			a = append(a, "-c:v:"+vi, "copy")
			continue
		}
		a = append(a, "-c:v:"+vi, name)
		if vnv {
			a = append(a, "-gpu:v:"+vi, strconv.Itoa(o.GPU))
		}
		if nv && !vnv {
			a = append(a, "-preset:v:"+vi, "veryfast")
		} else if p := nvPreset(t.Preset, name, o.FFmpegVer); p != "" {
			a = append(a, "-preset:v:"+vi, p)
		}
		if pr := codecProfile(t.Profile, name); pr != "" && !strings.HasPrefix(name, "mpeg2") {
			a = append(a, "-profile:v:"+vi, pr)
		}
		if t.Level != "" {
			lv := t.Level
			if strings.Contains(name, "hevc") || strings.Contains(name, "265") {
				lv = strings.TrimSuffix(lv, ".0")
			}
			a = append(a, "-level:v:"+vi, lv)
		}
		if t.Tune != "" && (strings.HasPrefix(name, "libx26") || vnv) {
			a = append(a, "-tune:v:"+vi, t.Tune)
		}
		rc := v.RC
		switch rc {
		case "cq":
			if vnv {
				a = append(a, "-rc:v:"+vi, "vbr", "-cq:v:"+vi, strconv.Itoa(max(v.CQ, 23)), "-b:v:"+vi, "0")
			} else if va {
				a = append(a, "-rc_mode:v:"+vi, "CQP", "-qp:v:"+vi, strconv.Itoa(max(v.CQ, 23)))
			} else {
				a = append(a, "-crf:v:"+vi, strconv.Itoa(max(v.CQ, 23)))
			}
		default:
			if v.Bitrate > 0 {
				br := strconv.Itoa(v.Bitrate) + "k"
				a = append(a, "-b:v:"+vi, br)
				mr := v.Maxrate
				if mr == 0 {
					mr = v.Bitrate
					if rc == "vbr" {
						mr = v.Bitrate * 2
					}
				}
				if rc == "vbr" {
					a = append(a, "-maxrate:v:"+vi, strconv.Itoa(mr)+"k", "-bufsize:v:"+vi, strconv.Itoa(mr*2)+"k")
				} else if o.XAccel && vnv {
					// Xaccel's NVENC "cbr": maxrate = bitrate, half-second VBV, encoder default rc
					a = append(a, "-maxrate:v:"+vi, br, "-bufsize:v:"+vi, strconv.Itoa(v.Bitrate/2)+"k")
				} else {
					// CBR: tight 1s VBV so the output stays on the configured bitrate
					a = append(a, "-minrate:v:"+vi, br, "-maxrate:v:"+vi, br, "-bufsize:v:"+vi, br)
					if name == "libx264" {
						a = append(a, "-nal-hrd:v:"+vi, "cbr")
					}
				}
				if vnv && !(o.XAccel && rc != "vbr") {
					a = append(a, "-rc:v:"+vi, map[bool]string{true: "vbr", false: "cbr"}[rc == "vbr"])
				} else if va {
					a = append(a, "-rc_mode:v:"+vi, map[bool]string{true: "VBR", false: "CBR"}[rc == "vbr"])
				}
			}
		}
		if t.GOP > 0 {
			gop := t.GOP
			// keep the keyframe interval in seconds equal across qualities
			if vf, _ := strconv.ParseFloat(v.FPS, 64); vf > 0 {
				if rf, _ := strconv.ParseFloat(t.FrameRate, 64); rf > 0 {
					gop = max(1, int(float64(gop)*vf/rf+0.5))
				}
			}
			a = append(a, "-g:v:"+vi, strconv.Itoa(gop), "-keyint_min:v:"+vi, strconv.Itoa(gop))
		}
		if vnv {
			a = append(a, "-bf:v:"+vi, strconv.Itoa(t.BFrames), "-forced-idr:v:"+vi, "1")
			if t.LowLatency {
				a = append(a, "-zerolatency:v:"+vi, "1")
			}
		}
		if v.FPS != "" && v.Codec != "copy" {
			a = append(a, "-r:v:"+vi, v.FPS)
		} else if fullHW && t.FrameRate != "" {
			a = append(a, "-r:v:"+vi, t.FrameRate)
		}
		for k, val := range map[string]string{"color_range": t.ColorRange, "colorspace": t.ColorSpace, "color_primaries": t.ColorPrim, "color_trc": t.ColorTRC} {
			if val != "" {
				a = append(a, "-"+k+":v:"+vi, val)
			}
		}
	}
	if t.VideoSync != "" && t.VideoSync != "auto" {
		vs := t.VideoSync
		hasOutFPS := fullHW && t.FrameRate != ""
		if !hasOutFPS {
			for _, v := range venc {
				if v.FPS != "" && v.Codec != "copy" {
					hasOutFPS = true
					break
				}
			}
		}
		if hasOutFPS && (vs == "passthrough" || vs == "vfr" || vs == "0" || vs == "2") {
			vs = "cfr"
		}
		if o.FFmpegVer >= 5 {
			a = append(a, "-fps_mode", vs)
		} else {
			a = append(a, "-vsync", vs)
		}
	}
	var af []string
	if t.AudioVolume > 0 && t.AudioVolume != 1 {
		af = append(af, fmt.Sprintf("volume=%.2f", t.AudioVolume))
	}
	if t.AudioNormalize {
		af = append(af, "loudnorm=I=-16:TP=-1.5:LRA=11")
	}
	if t.AudioDelay != 0 {
		af = append(af, fmt.Sprintf("adelay=%d:all=1", t.AudioDelay))
	}
	// every mapped audio stream gets every audio encoder: out index = map*len(aenc)+encoder
	for i := range len(amaps) * len(aenc) {
		ae, amap := aenc[i%len(aenc)], amaps[i/len(aenc)]
		// a single map+encoder may expand to several tracks ("0:a"): apply options to all of them
		ai := ":" + strconv.Itoa(i)
		if len(amaps)*len(aenc) == 1 {
			ai = ""
		}
		a = append(a, "-map", amap)
		if ae.Codec == "copy" || ae.Codec == "" {
			a = append(a, "-c:a"+ai, "copy")
			continue
		}
		a = append(a, "-c:a"+ai, audioEncFor(st.FFmpegPath, ae.Codec))
		if ae.Bitrate > 0 {
			a = append(a, "-b:a"+ai, strconv.Itoa(ae.Bitrate)+"k")
		}
		if t.AudioChannels > 0 {
			a = append(a, "-ac:a"+ai, strconv.Itoa(t.AudioChannels))
		}
		if t.AudioRate > 0 {
			a = append(a, "-ar:a"+ai, strconv.Itoa(t.AudioRate))
		}
		if len(af) > 0 {
			a = append(a, "-filter:a"+ai, strings.Join(af, ","))
		}
	}
	// extra DRM audio tracks from secondary inputs
	extraA := 0
	for i := range o.Inputs2 {
		if o.AudioInput == 0 && strings.Contains(o.Inputs2[i], "audio") {
			a = append(a, "-map", fmt.Sprintf("%d:a?", i+1), "-c:a:"+strconv.Itoa(len(amaps)*len(aenc)+extraA), "copy")
			extraA++
		}
	}
	hasSubs := false
	if t.SubMode == "copy" || t.SubMode == "webvtt" {
		if len(smaps) == 0 {
			smaps = []string{"0:s?"}
		}
		for _, sm := range smaps {
			a = append(a, "-map", sm)
		}
		if t.SubMode == "webvtt" {
			a = append(a, "-c:s", "webvtt")
		} else {
			a = append(a, "-c:s", "copy")
		}
		hasSubs = true
	}
	if t.PIDMap != "" {
		for _, p := range strings.Split(t.PIDMap, ",") {
			if kv := strings.SplitN(strings.TrimSpace(p), "=", 2); len(kv) == 2 {
				a = append(a, "-streamid", kv[0]+":"+kv[1])
			}
		}
	}
	if t.ServiceName != "" {
		a = append(a, "-metadata", "service_name="+t.ServiceName)
	}
	if t.ServiceProv != "" {
		a = append(a, "-metadata", "service_provider="+t.ServiceProv)
	}
	if t.RemoveCC || subNoCC {
		a = append(a, "-a53cc", "0")
	}
	if s.MemMaxMB > 0 {
		a = append(a, "-max_muxing_queue_size", "1024")
	}
	if x := strings.TrimSpace(t.ExtraArgs); x != "" {
		a = append(a, strings.Fields(x)...)
	}

	// ---- outputs via tee
	nv_ := len(venc)
	na := len(amaps)*len(aenc) + extraA
	var slaves []string
	var variants []Variant
	served := map[string]bool{}
	httpN := 0
	// re-send encoder SPS/PPS on keyframes so TS viewers can join mid-stream;
	// copied streams get them from mp4toannexb. tee re-indexes streams per slave,
	// so match by type: an index could hit the audio stream and corrupt AAC.
	// mpegts holds packets max_delay (0.7s default) ahead of PCR; players buffer that much
	mx := ""
	if s.Transcode.LowLatency {
		mx = ":max_delay=200000"
	}
	dx := func(vs []int) string {
		for _, v := range vs {
			if v < len(venc) && !copyMode && venc[v].Codec != "copy" {
				return ":bsfs/v=dump_extra" + mx
			}
		}
		return mx
	}
	// one wildcard audio map ("0:a") may carry several tracks: outputs without an explicit audio pick get all of them
	allA := len(amaps) == 1 && len(aenc) == 1 && extraA == 0 && wildMap(amaps[0], "a")
	for oi, out := range s.Outputs {
		if out.Disabled {
			continue
		}
		vs := out.Video
		as := out.Audio
		selector := func(vs, as []int, nv, na int) string {
			x := selector(vs, as, nv, na)
			if allA && len(out.Audio) == 0 {
				x = strings.Replace(x, "a:0", "a", 1)
			}
			if hasSubs && t.SubMode == "copy" {
				x += ",s"
			}
			return x
		}
		master := out.Type == "hls_master" || (out.Type == "hls" && (len(vs) > 1 || len(vs) == 0 && nv_ > 1))
		if len(vs) == 0 {
			vs = []int{0}
		}
		if len(as) == 0 {
			as = seq(na)
		} else if len(amaps) > 1 {
			// output picks encoders; give it that encoder for every mapped audio stream
			var x []int
			for m := range amaps {
				for _, e := range as {
					x = append(x, m*len(aenc)+e)
				}
			}
			as = x
		}
		hlsTime := out.HLSTime
		if hlsTime == 0 {
			hlsTime = max(st.DefaultHLSTime, 2)
		}
		hlsList := out.HLSList
		if hlsList == 0 {
			hlsList = max(st.DefaultHLSList, 4)
		}
		name := out.Name
		if name == "" {
			name = "o" + strconv.Itoa(oi)
		}
		gwPath := strconv.FormatInt(s.ID, 10)
		if out.Name != "" {
			gwPath += "_" + out.Name
		}
		// the gateway republishes one path over RTMP, RTSP and SRT, so publish it once over RTSP
		if o.Gateway != "" && out.URL == "" && (out.Type == "rtmp" || out.Type == "rtmp_push" || out.Type == "rtsp" || out.Type == "srt") {
			if served[gwPath] {
				continue
			}
			served[gwPath] = true
			out.Type = "rtsp"
		}
		switch out.Type {
		case "hls", "hls_master":
			if master {
				vs = seq(nv_)
			}
			for _, v := range vs {
				if v >= nv_ {
					continue
				}
				dir := filepath.Join(o.HLSRoot, fmt.Sprintf("%s_v%d", name, v))
				if !master && len(vs) == 1 {
					dir = filepath.Join(o.HLSRoot, name)
				}
				sel := fmt.Sprintf("v:%d", v)
				for _, x := range as {
					if x < na {
						sel += fmt.Sprintf(",a:%d", x)
					}
				}
				if allA && len(out.Audio) == 0 {
					sel = strings.Replace(sel, "a:0", "a", 1)
				}
				flags := "delete_segments+omit_endlist+temp_file+independent_segments"
				seg := "%d.ts"
				fmp4 := ""
				if v < len(venc) && isHEVC(venc[v].Codec) {
					seg, fmp4 = "%d.m4s", ":hls_segment_type=fmp4:hls_fmp4_init_filename=init.mp4"
				} else {
					fmp4 = dx([]int{v})
				}
				opt := fmt.Sprintf("select=\\'%s\\':f=hls:hls_time=%d:hls_list_size=%d:hls_flags=%s:hls_delete_threshold=2:hls_allow_cache=0%s:hls_segment_filename=%s", sel, hlsTime, hlsList, flags, fmp4, escTee(filepath.Join(dir, seg)))
				if hasSubs && t.SubMode == "copy" && seg == "%d.ts" {
					// hls muxer only takes WebVTT subtitles; keep copied subs in the TS segments like Xaccel's ssegment
					opt = fmt.Sprintf("select=\\'%s,s\\':f=ssegment:segment_format=mpegts:segment_list_flags=live:segment_time=%d:segment_list_size=%d:segment_wrap=%d:segment_list=%s", sel, hlsTime, hlsList, hlsList+6, escTee(filepath.Join(dir, "index.m3u8")))
					slaves = append(slaves, "["+opt+"]"+escTee(filepath.Join(dir, seg)))
				} else {
					slaves = append(slaves, "["+opt+"]"+escTee(filepath.Join(dir, "index.m3u8")))
				}
				ve := venc[v]
				variants = append(variants, Variant{Dir: filepath.Base(dir), Name: def(ve.Name, ve.Size), Size: ve.Size, Bitrate: ve.Bitrate, Master: master, Output: name})
			}
		case "dash":
			dir := filepath.Join(o.HLSRoot, name)
			sel := selector(vs, as, nv_, na)
			slaves = append(slaves, fmt.Sprintf("[select=\\'%s\\':f=dash:seg_duration=%d:window_size=%d:remove_at_exit=1:use_template=1:use_timeline=1:streaming=1]%s", sel, hlsTime, hlsList, escTee(filepath.Join(dir, "manifest.mpd"))))
		case "http":
			if o.HTTPPipe {
				slaves = append(slaves, fmt.Sprintf("[select=\\'%s\\':f=mpegts:mpegts_flags=+resend_headers%s:onfail=ignore]pipe\\:%d", selector(vs, as, nv_, na), dx(vs), 4+httpN))
				httpN++
			}
		case "rtmp", "rtmp_push":
			u := out.URL
			if u == "" {
				u = "rtmp://" + def(o.Gateway, "127.0.0.1") + ":1935/live/" + gwPath
			}
			sel := selectorTee(vs[:1], as[:min(1, len(as))], nv_, na)
			slaves = append(slaves, fmt.Sprintf("[select=\\'%s\\':f=flv:onfail=ignore]%s", sel, escTee(u)))
		case "rtsp":
			u := out.URL
			if u == "" {
				u = "rtsp://" + def(o.Gateway, "127.0.0.1") + ":8554/live/" + gwPath
			}
			slaves = append(slaves, fmt.Sprintf("[select=\\'%s\\':f=rtsp:rtsp_transport=tcp:onfail=ignore]%s", selector(vs, as, nv_, na), escTee(u)))
		case "srt", "srt_listener":
			u := out.URL
			if u == "" {
				u = "srt://" + def(o.Gateway, "127.0.0.1") + ":8890?streamid=publish:live/" + gwPath + "&pkt_size=1316"
			}
			if out.Type == "srt_listener" && out.Port > 0 {
				u = fmt.Sprintf("srt://0.0.0.0:%d?mode=listener&pkt_size=1316", out.Port)
			} else if out.Type == "srt_listener" && !strings.Contains(u, "mode=") {
				u += sepq(u) + "mode=listener"
			}
			if !strings.Contains(u, "pkt_size") {
				u += sepq(u) + "pkt_size=1316"
			}
			if out.Passwd != "" && !strings.Contains(u, "passphrase") {
				u += "&passphrase=" + url.QueryEscape(out.Passwd)
			}
			if out.Latency > 0 && !strings.Contains(u, "latency") {
				u += "&latency=" + strconv.Itoa(out.Latency*1000)
			}
			slaves = append(slaves, fmt.Sprintf("[select=\\'%s\\':f=mpegts%s:onfail=ignore]%s", selector(vs, as, nv_, na), dx(vs), escTee(u)))
		case "udp", "tcp":
			u := out.URL
			if out.Type == "udp" && !strings.Contains(u, "pkt_size") {
				u += sepq(u) + "pkt_size=1316"
			}
			slaves = append(slaves, fmt.Sprintf("[select=\\'%s\\':f=mpegts%s:onfail=ignore]%s", selector(vs, as, nv_, na), dx(vs), escTee(u)))
		case "rtp":
			slaves = append(slaves, fmt.Sprintf("[select=\\'%s\\':f=rtp_mpegts:onfail=ignore]%s", selector(vs, as, nv_, na), escTee(out.URL)))
		case "file":
			u := out.URL
			f := "mpegts"
			if strings.HasSuffix(u, ".mp4") || strings.HasSuffix(u, ".mkv") {
				f = map[bool]string{true: "mp4", false: "matroska"}[strings.HasSuffix(u, ".mp4")]
				if f == "mp4" {
					f = "mp4:movflags=+frag_keyframe+empty_moov"
				}
			}
			slaves = append(slaves, fmt.Sprintf("[select=\\'%s\\':f=%s:onfail=ignore]%s", selector(vs, as, nv_, na), f, escTee(u)))
		}
	}
	if o.HTTPPipe {
		sel := selector([]int{0}, seq(na), nv_, na)
		slaves = append(slaves, fmt.Sprintf("[select=\\'%s\\':f=mpegts:mpegts_flags=+resend_headers%s:onfail=ignore]pipe\\:3", sel, dx([]int{0})))
	}
	if len(slaves) == 0 {
		return nil, nil, fmt.Errorf("stream has no enabled outputs")
	}
	for i, v := range venc {
		tag := "0"
		if isHEVC(v.Codec) {
			tag = "hvc1"
		}
		a = append(a, fmt.Sprintf("-tag:v:%d", i), tag)
	}
	if fullHW && o.FFmpegVer >= 5 {
		// keeps CUDA frames on the GPU when the decoder reinitialises (file loop, source switch)
		a = append(a, "-noautoscale")
	}
	a = append(a, "-flags", "+global_header", "-f", "tee", "-use_fifo", "1", "-fifo_options", "queue_size=4096:drop_pkts_on_overflow=1:attempt_recovery=1:recover_any_error=1:recovery_wait_time=1:restart_with_keyframe=1", strings.Join(slaves, "|"))
	return a, variants, nil
}

type Variant struct {
	Dir     string `json:"dir"`
	Name    string `json:"name"`
	Size    string `json:"size"`
	Bitrate int    `json:"bitrate"`
	Master  bool   `json:"master"`
	Output  string `json:"output"`
}

func nvPreset(p, enc string, ver int) string {
	nv, x26 := strings.Contains(enc, "nvenc"), strings.HasPrefix(enc, "libx26")
	if p == "" {
		if nv {
			if ver >= 5 {
				return "p4"
			}
			return "fast"
		}
		if x26 {
			return "veryfast"
		}
		return ""
	}
	if nv {
		if m, ok := map[string]string{"ultrafast": "fast", "superfast": "fast", "veryfast": "fast", "faster": "fast", "slower": "slow", "veryslow": "slow"}[p]; ok {
			return m
		}
		if ver < 5 && len(p) == 2 && p[0] == 'p' {
			return map[string]string{"p1": "fast", "p2": "fast", "p3": "medium", "p4": "medium", "p5": "slow", "p6": "slow", "p7": "slow"}[p]
		}
		return p
	}
	if x26 {
		if m, ok := map[string]string{"p1": "ultrafast", "p2": "superfast", "p3": "veryfast", "p4": "faster", "p5": "fast", "p6": "medium", "p7": "slow",
			"hp": "veryfast", "hq": "slow", "llhp": "ultrafast", "llhq": "veryfast", "ll": "superfast", "bd": "slow", "lossless": "medium"}[p]; ok {
			return m
		}
		return p
	}
	if strings.HasSuffix(enc, "_qsv") {
		return p
	}
	return ""
}

// codecProfile drops profile names that the selected encoder can't use
// (e.g. "high" on HEVC or "main10" on H.264) instead of failing the stream.
func codecProfile(p, enc string) string {
	hevc := strings.Contains(enc, "hevc") || strings.Contains(enc, "265")
	switch {
	case hevc && (p == "baseline" || p == "high" || p == "high444p" || p == "mainsp"):
		return "main"
	case hevc && p == "main12":
		return "rext"
	case strings.HasPrefix(enc, "libx264") && p == "high444p":
		return "high444"
	case !hevc && (p == "main10" || p == "main12" || p == "mainsp" || p == "rext"):
		return "high"
	case strings.Contains(enc, "av1"):
		return ""
	}
	return p
}

// HTTPOutputs lists the 1-based numbers of enabled HTTP outputs in the order
// their MPEG-TS pipes are passed to ffmpeg (fd 4, 5, ...).
func HTTPOutputs(s *models.Stream) []int {
	var r []int
	for i, o := range s.Outputs {
		if o.Type == "http" && !o.Disabled {
			r = append(r, i+1)
		}
	}
	return r
}

func outKind(t string) string {
	if t == "hls_master" {
		return "hls"
	}
	return t
}

// OutputFile is the public file name of output oi (Xaccel style):
// /stream/{id}/{file}.m3u8 for HLS, /stream/{id}/{file}.ts for HTTP.
// Unnamed outputs are "index" for the first of their kind, else their number.
func OutputFile(s *models.Stream, oi int) string {
	o := s.Outputs[oi]
	if o.File != "" {
		return o.File
	}
	for i := 0; i < oi; i++ {
		if outKind(s.Outputs[i].Type) == outKind(o.Type) && s.Outputs[i].File == "" {
			return strconv.Itoa(oi + 1)
		}
	}
	return "index"
}

// OutputDir is the directory (under the stream root) holding output oi's HLS/DASH files.
func OutputDir(s *models.Stream, oi int) string {
	if n := s.Outputs[oi].Name; n != "" {
		return n
	}
	return "o" + strconv.Itoa(oi)
}

var selectorTee = selector

// wildMap: map selects every stream of the kind ("0:a", "0:a?", "a").
func wildMap(m, kind string) bool {
	m = strings.TrimSuffix(strings.TrimPrefix(m, "0:"), "?")
	return m == kind
}

func selector(vs, as []int, nv, na int) string {
	var p []string
	for _, v := range vs {
		if v < nv {
			p = append(p, fmt.Sprintf("v:%d", v))
		}
	}
	for _, x := range as {
		if x < na {
			p = append(p, fmt.Sprintf("a:%d", x))
		}
	}
	return strings.Join(p, ",")
}

func seq(n int) []int {
	r := make([]int, n)
	for i := range r {
		r[i] = i
	}
	return r
}

func splitSize(s string) (string, string) {
	s = strings.ToLower(strings.ReplaceAll(s, ":", "x"))
	if p := strings.SplitN(s, "x", 2); len(p) == 2 {
		return def(p[0], "-2"), def(p[1], "-2")
	}
	return "-2", s
}

func def(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func sepq(u string) string {
	if strings.Contains(u, "?") {
		return "&"
	}
	return "?"
}

func escTee(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `|`, `\|`, `[`, `\[`, `]`, `\]`, `:`, `\:`)
	return r.Replace(s)
}

func escFilter(s string) string {
	r := strings.NewReplacer(`\`, `\\\\`, `'`, `\\\'`, `:`, `\\:`, `,`, `\,`, `;`, `\;`, `[`, `\[`, `]`, `\]`)
	return r.Replace(s)
}

func escText(s string) string {
	r := strings.NewReplacer(`\`, `\\\\`, `'`, `\\\'`, `:`, `\\:`, `%`, `\\%`, `,`, `\,`)
	return r.Replace(s)
}

// inputQueue sizes the demuxer queue; FFmpeg 9 made -thread_queue_size a muxer-only option.
func inputQueue(ffVer int) []string {
	if ffVer >= 9 {
		return nil
	}
	return []string{"-thread_queue_size", "1024"}
}
