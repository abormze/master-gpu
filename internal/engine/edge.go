package engine

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func isManifest(in string) bool {
	base, _ := SplitInputKey(in)
	u, err := url.Parse(base)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && strings.HasSuffix(strings.ToLower(u.Path), ".mpd")
}

var edgeClient = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// resolveEdge pins a redirecting DASH manifest to the edge host it redirects to, so
// manifest refreshes and segments come from one CDN node (Xaccel's dynamic_url).
func resolveEdge(ctx context.Context, in, ua string) string {
	base, _ := SplitInputKey(in)
	suffix := in[len(base):]
	cur := base
	for hop := 0; hop < 5; hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cur, nil)
		if err != nil {
			break
		}
		if ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		resp, err := edgeClient.Do(req)
		if err != nil {
			break
		}
		resp.Body.Close()
		loc := resp.Header.Get("Location")
		if resp.StatusCode < 300 || resp.StatusCode >= 400 || loc == "" {
			break
		}
		u, err := resp.Request.URL.Parse(loc)
		if err != nil {
			break
		}
		cur = u.String()
	}
	if cur == base {
		return in
	}
	if suffix != "" && strings.Contains(cur, "?") {
		suffix = "&" + suffix[1:]
	}
	return cur + suffix
}
