package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Master GPU FFmpeg build with the TTML subtitle renderer, DASH CENC keys and the RTMP/FLV
// codec-tag fix (built on Ubuntu 20.04, libraries in lib/). It is used only by streams that
// burn source subtitles when the panel FFmpeg cannot; it is kept outside /opt/mastergpu/ffmpeg
// so pickFFmpeg never makes it the panel-wide FFmpeg.
const (
	ttmlBundleVer = "7.1.6-mgpu2"
	ttmlBundleURL = "https://github.com/abormze/master-gpu/releases/download/ffmpeg-" + ttmlBundleVer + "/ffmpeg-" + ttmlBundleVer + "-linux-amd64.tar.gz"
	ttmlBundleDir = "/opt/mastergpu/ttml-ffmpeg"
)

func ttmlBundlePath() string { return filepath.Join(ttmlBundleDir, ttmlBundleVer, "ffmpeg") }

func ensureTTMLBundle() error {
	dst := filepath.Join(ttmlBundleDir, ttmlBundleVer)
	if fileExists(filepath.Join(dst, "ffmpeg")) {
		return nil
	}
	cl := &http.Client{Timeout: 5 * time.Minute}
	sum, err := httpText(cl, ttmlBundleURL+".sha256")
	if err != nil {
		return err
	}
	want := strings.Fields(sum)[0]
	resp, err := cl.Get(ttmlBundleURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download status %d", resp.StatusCode)
	}
	tmp := dst + ".tmp"
	os.RemoveAll(tmp)
	if err := os.MkdirAll(filepath.Join(tmp, "lib"), 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	h := sha256.New()
	gz, err := gzip.NewReader(io.TeeReader(resp.Body, h))
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		hd, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(strings.TrimPrefix(hd.Name, "./"))
		dir, base := filepath.Split(name)
		if hd.Typeflag != tar.TypeReg || !(dir == "" && (base == "ffmpeg" || base == "ffprobe") || dir == "lib/" && strings.Contains(base, ".so")) {
			continue
		}
		f, err := os.OpenFile(filepath.Join(tmp, name), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, tr)
		f.Close()
		if err != nil {
			return err
		}
	}
	io.Copy(io.Discard, resp.Body)
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("sha256 mismatch")
	}
	if !fileExists(filepath.Join(tmp, "ffmpeg")) {
		return fmt.Errorf("ffmpeg missing in archive")
	}
	if err := os.MkdirAll(ttmlBundleDir, 0o755); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func httpText(cl *http.Client, url string) (string, error) {
	resp, err := cl.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("%s: status %d", filepath.Base(url), resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if len(strings.Fields(string(b))) == 0 {
		return "", fmt.Errorf("empty checksum")
	}
	return string(b), err
}
