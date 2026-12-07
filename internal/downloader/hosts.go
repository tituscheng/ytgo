package downloader

import (
	"net/url"
	"strconv"
	"strings"
)

// backupURLs is fallbackURLs; tests swap it to point at local servers.
var backupURLs = fallbackURLs

// fallbackURLs returns the backup-host URLs for a googlevideo.com stream URL,
// in the order YouTube's player tries them, or nil for any other URL.
//
// A videoplayback URL names its edge servers in mn= (primary first) and the
// replica number in mvi=. The player falls back to rr{mvi}---{mn[i]}. An edge
// can fail on part of a file, with HTTP 503 or a body cut off at a block
// boundary, every time, while a backup edge serves the same bytes. Only the
// host changes: the signed query string is kept byte for byte.
func fallbackURLs(raw string) []string {
	u, err := url.Parse(raw)
	if err != nil || !strings.HasSuffix(u.Hostname(), ".googlevideo.com") {
		return nil
	}
	q := u.Query()
	mn := strings.Split(q.Get("mn"), ",")
	if len(mn) < 2 {
		return nil
	}
	replica := q.Get("mvi")
	if _, err := strconv.Atoi(replica); err != nil {
		// Fall back to the primary host's own replica number (rrN---...).
		host := u.Hostname()
		dash := strings.Index(host, "---")
		if !strings.HasPrefix(host, "rr") || dash < 3 {
			return nil
		}
		replica = host[2:dash]
	}
	var out []string
	for i, node := range mn[1:] {
		node = strings.TrimSpace(node)
		if node == "" || !strings.HasPrefix(node, "sn-") {
			continue
		}
		alt := *u
		alt.Host = "rr" + replica + "---" + node + ".googlevideo.com"
		if u.Port() != "" {
			alt.Host += ":" + u.Port()
		}
		alt.RawQuery = u.RawQuery + "&fallback_count=" + strconv.Itoa(i+1)
		out = append(out, alt.String())
	}
	return out
}
