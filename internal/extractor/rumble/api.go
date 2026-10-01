package rumble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const embedJSURL = "https://rumble.com/embedJS/u3/"

type streamEntry struct {
	URL  string `json:"url"`
	Meta struct {
		Bitrate int   `json:"bitrate"`
		Size    int64 `json:"size"`
		W       int   `json:"w"`
		H       int   `json:"h"`
		Live    bool  `json:"live"`
	} `json:"meta"`
}

type embedResponse struct {
	Title    string  `json:"title"`
	Duration int     `json:"duration"`
	PubDate  string  `json:"pubDate"`
	FPS      float64 `json:"fps"`
	I        string  `json:"i"`
	Author   struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	} `json:"author"`
	CC json.RawMessage `json:"cc"`
	T  []struct {
		I string `json:"i"`
		W int    `json:"w"`
		H int    `json:"h"`
	} `json:"t"`
	UA map[string]json.RawMessage `json:"ua"`
	U  map[string]json.RawMessage `json:"u"`
}

// fetchVideo prefers the embed page. embedJS/u3 and embedJS/u4 return
// Cloudflare HTTP 403 ("Just a moment") to this client, while the embed
// HTML inlines the same player JSON.
func fetchVideo(ctx context.Context, client *http.Client, apiBase, videoID string) (*embedResponse, error) {
	if apiBase != "" {
		return fetchEmbedJSON(ctx, client, apiBase, videoID)
	}

	video, pageErr := fetchEmbedPage(ctx, client, videoID)
	if pageErr == nil {
		return video, nil
	}

	video, apiErr := fetchEmbedJSON(ctx, client, "", videoID)
	if apiErr == nil {
		return video, nil
	}
	return nil, errors.Join(pageErr, apiErr)
}

func fetchEmbedPage(ctx context.Context, client *http.Client, videoID string) (*embedResponse, error) {
	pageURL := "https://rumble.com/embed/" + videoID + "/"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch Rumble embed page: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch Rumble embed page: HTTP %d", resp.StatusCode)
	}

	raw, err := inlinePlayerJSON(body, videoID)
	if err != nil {
		return nil, err
	}

	var video embedResponse
	if err := json.Unmarshal(raw, &video); err != nil {
		return nil, fmt.Errorf("parse Rumble embed page: %w", err)
	}
	if err := validateEmbed(&video, videoID); err != nil {
		return nil, err
	}
	return &video, nil
}

// inlinePlayerJSON returns the object assigned to m.f["videoID"] in the embed page.
// The player appends a non-JSON tail, loaded:h(), which is stripped.
func inlinePlayerJSON(html []byte, videoID string) ([]byte, error) {
	marker := `m.f["` + videoID + `"]`
	idx := bytes.Index(html, []byte(marker))
	if idx < 0 {
		return nil, fmt.Errorf("Rumble embed page has no player JSON for %s", videoID)
	}

	rest := bytes.TrimLeft(html[idx+len(marker):], " \t\r\n")
	if len(rest) == 0 || rest[0] != '=' {
		return nil, fmt.Errorf("Rumble embed page player JSON is malformed for %s", videoID)
	}
	rest = bytes.TrimLeft(rest[1:], " \t\r\n")
	if len(rest) == 0 || rest[0] != '{' {
		return nil, fmt.Errorf("Rumble embed page player JSON is malformed for %s", videoID)
	}

	end, err := matchingBrace(rest)
	if err != nil {
		return nil, fmt.Errorf("Rumble embed page player JSON is malformed for %s: %w", videoID, err)
	}
	return stripPlayerJSTail(rest[:end+1]), nil
}

func matchingBrace(b []byte) (int, error) {
	depth := 0
	inString := false
	escape := false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if inString {
			if escape {
				escape = false
				continue
			}
			if c == '\\' {
				escape = true
				continue
			}
			if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i, nil
			}
		}
	}
	return 0, fmt.Errorf("unterminated player JSON")
}

func stripPlayerJSTail(raw []byte) []byte {
	const tail = ",loaded:h()}"
	if bytes.HasSuffix(raw, []byte(tail)) {
		out := make([]byte, 0, len(raw)-len(tail)+1)
		out = append(out, raw[:len(raw)-len(tail)]...)
		return append(out, '}')
	}
	return raw
}

func fetchEmbedJSON(ctx context.Context, client *http.Client, apiBase, videoID string) (*embedResponse, error) {
	base := apiBase
	if base == "" {
		base = embedJSURL
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("request", "video")
	q.Set("ver", "2")
	q.Set("v", videoID)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch Rumble embedJS: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(body)) == "false" {
		return nil, fmt.Errorf("Rumble video not found: %s", videoID)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch Rumble embedJS: HTTP %d", resp.StatusCode)
	}

	var video embedResponse
	if err := json.Unmarshal(body, &video); err != nil {
		return nil, fmt.Errorf("parse Rumble embedJS: %w", err)
	}
	if err := validateEmbed(&video, videoID); err != nil {
		return nil, err
	}
	return &video, nil
}

func validateEmbed(video *embedResponse, videoID string) error {
	if video.Title == "" && len(video.UA) == 0 && len(video.U) == 0 {
		return fmt.Errorf("empty Rumble video response: %s", videoID)
	}
	return nil
}

func parseUploadDate(pubDate string) string {
	if pubDate == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, pubDate)
	if err != nil {
		return ""
	}
	return t.Format("20060102")
}
