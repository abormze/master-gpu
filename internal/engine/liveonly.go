package engine

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
)

// hlsLive reports whether an HLS source is currently live: its (first) media
// playlist has no #EXT-X-ENDLIST and is not PLAYLIST-TYPE:VOD. Non-HLS inputs and
// transient network errors count as live so normal restart handling applies.
func hlsLive(ctx context.Context, in, ua, referer string) (bool, string) {
	ext := strings.ToLower(path.Ext(strings.SplitN(in, "?", 2)[0]))
	if ext != ".m3u8" && ext != ".mpd" {
		return true, ""
	}
	get := func(u string) (string, int, error) {
		c, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		rq, err := http.NewRequestWithContext(c, "GET", u, nil)
		if err != nil {
			return "", 0, err
		}
		if ua == "" {
			ua = "Mozilla/5.0"
		}
		rq.Header.Set("User-Agent", ua)
		if referer != "" {
			rq.Header.Set("Referer", referer)
		}
		r, err := http.DefaultClient.Do(rq)
		if err != nil {
			return "", 0, err
		}
		defer r.Body.Close()
		b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		return string(b), r.StatusCode, err
	}
	body, code, err := get(in)
	if err != nil {
		return true, ""
	}
	if code >= 400 {
		return false, fmt.Sprintf("source HTTP %d", code)
	}
	if ext == ".mpd" {
		if mpdStatic.MatchString(body) {
			return false, "source not live (static MPD)"
		}
		return true, ""
	}
	if strings.Contains(body, "#EXT-X-STREAM-INF") {
		lines := strings.Split(body, "\n")
		for i, l := range lines {
			if !strings.HasPrefix(l, "#EXT-X-STREAM-INF") {
				continue
			}
			for _, v := range lines[i+1:] {
				if v = strings.TrimSpace(v); v != "" && !strings.HasPrefix(v, "#") {
					base, _ := url.Parse(in)
					ref, err := url.Parse(v)
					if base == nil || err != nil {
						return true, ""
					}
					if body, code, err = get(base.ResolveReference(ref).String()); err != nil {
						return true, ""
					}
					if code >= 400 {
						return false, fmt.Sprintf("source HTTP %d", code)
					}
					break
				}
			}
			break
		}
	}
	if strings.Contains(body, "#EXT-X-ENDLIST") || strings.Contains(body, "#EXT-X-PLAYLIST-TYPE:VOD") {
		return false, "source not live (VOD / ended)"
	}
	return true, ""
}

var mpdStatic = regexp.MustCompile(`<MPD[^>]*\stype="static"`)

var probeClient = &http.Client{
	Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	},
}

// sourceReady probes whether a source URL is back online and serving live media.
func sourceReady(ctx context.Context, in, ua, referer, headers string) bool {
	u, _ := SplitInputKey(strings.TrimSpace(in))
	pu, err := url.Parse(u)
	if err != nil || pu.Host == "" {
		return false
	}
	switch strings.ToLower(pu.Scheme) {
	case "http", "https":
		return httpSourceReady(ctx, u, ua, referer, headers)
	case "rtsp", "rtmp", "rtmps", "tcp":
		host := pu.Host
		if _, _, err := net.SplitHostPort(host); err != nil {
			defPort := map[string]string{"rtsp": "554", "rtmp": "1935", "rtmps": "443"}[strings.ToLower(pu.Scheme)]
			if defPort == "" {
				return false
			}
			host = net.JoinHostPort(host, defPort)
		}
		var d net.Dialer
		c, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		conn, err := d.DialContext(c, "tcp", host)
		if err != nil {
			return false
		}
		conn.Close()
		return true
	default:
		return false
	}
}

func httpSourceReady(ctx context.Context, in, ua, referer, headers string) bool {
	doGet := func(target string) (*http.Response, context.CancelFunc, error) {
		c, cancel := context.WithTimeout(ctx, 6*time.Second)
		rq, err := http.NewRequestWithContext(c, "GET", target, nil)
		if err != nil {
			cancel()
			return nil, nil, err
		}
		if ua == "" {
			ua = "Mozilla/5.0"
		}
		rq.Header.Set("User-Agent", ua)
		if referer != "" {
			rq.Header.Set("Referer", referer)
		}
		for _, l := range strings.Split(headers, "\n") {
			if k, v, ok := strings.Cut(strings.TrimSpace(l), ":"); ok && k != "" {
				rq.Header.Set(strings.TrimSpace(k), strings.TrimSpace(v))
			}
		}
		r, err := probeClient.Do(rq)
		if err != nil {
			cancel()
			return nil, nil, err
		}
		return r, cancel, nil
	}
	r, cancel, err := doGet(in)
	if err != nil {
		return false
	}
	defer cancel()
	defer r.Body.Close()
	if r.StatusCode < 200 || r.StatusCode >= 300 {
		return false
	}
	ext := strings.ToLower(path.Ext(strings.SplitN(in, "?", 2)[0]))
	if ext == ".m3u8" {
		b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			return false
		}
		body := string(b)
		if !strings.Contains(body, "#EXTM3U") {
			return false
		}
		if strings.Contains(body, "#EXT-X-STREAM-INF") {
			lines := strings.Split(body, "\n")
			for i, l := range lines {
				if !strings.HasPrefix(l, "#EXT-X-STREAM-INF") {
					continue
				}
				for _, v := range lines[i+1:] {
					if v = strings.TrimSpace(v); v != "" && !strings.HasPrefix(v, "#") {
						base, _ := url.Parse(in)
						ref, err := url.Parse(v)
						if base == nil || err != nil {
							return false
						}
						r2, c2, err := doGet(base.ResolveReference(ref).String())
						if err != nil {
							return false
						}
						defer c2()
						defer r2.Body.Close()
						if r2.StatusCode < 200 || r2.StatusCode >= 300 {
							return false
						}
						b2, err := io.ReadAll(io.LimitReader(r2.Body, 1<<20))
						if err != nil {
							return false
						}
						body = string(b2)
						break
					}
				}
				break
			}
		}
		if !strings.Contains(body, "#EXTINF") {
			return false
		}
		return !strings.Contains(body, "#EXT-X-ENDLIST") && !strings.Contains(body, "#EXT-X-PLAYLIST-TYPE:VOD")
	}
	if ext == ".mpd" {
		b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			return false
		}
		body := string(b)
		return strings.Contains(body, "<MPD") && !mpdStatic.MatchString(body)
	}
	var buf [188]byte
	_, err = io.ReadFull(r.Body, buf[:])
	return err == nil
}
