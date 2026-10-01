package rumble

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tituscheng/ytgo/internal/extractor"
	"github.com/tituscheng/ytgo/internal/format"
)

func TestSuitable(t *testing.T) {
	e := NewExtractor(0)

	tests := []struct {
		name string
		url  string
		want bool
	}{
		{
			name: "embed",
			url:  "https://rumble.com/embed/v5pv5f",
			want: true,
		},
		{
			name: "embed with prefix",
			url:  "https://rumble.com/embed/ufe9n.v5pv5f",
			want: true,
		},
		{
			name: "video page",
			url:  "https://rumble.com/vdmum1-moose-the-dog-helps-girls-dig-a-snow-fort.html",
			want: true,
		},
		{
			name: "channel page",
			url:  "https://rumble.com/c/Styxhexenhammer666",
			want: false,
		},
		{
			name: "browse",
			url:  "https://rumble.com/browse/live",
			want: false,
		},
		{
			name: "youtube",
			url:  "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, e.Suitable(tt.url))
		})
	}
}

func TestParseEmbedVideoID(t *testing.T) {
	id, ok := parseEmbedVideoID("https://rumble.com/embed/ufe9n.v5pv5f")
	require.True(t, ok)
	assert.Equal(t, "v5pv5f", id)
}

func TestParseFormats(t *testing.T) {
	video := &embedResponse{
		FPS: 29.97,
		UA: map[string]json.RawMessage{
			"mp4": json.RawMessage(`{"360":{"url":"https://cdn.example/360.mp4","meta":{"bitrate":631,"size":100,"w":640,"h":360}},"720":{"url":"https://cdn.example/720.mp4","meta":{"bitrate":1957,"size":200,"w":1280,"h":720}}}`),
			"hls": json.RawMessage(`{"auto":{"url":"https://rumble.com/live-hls/test/playlist.m3u8","meta":{"live":true}}}`),
		},
	}

	formats := parseFormats(video)
	require.Len(t, formats, 3)

	byID := indexFormats(formats)
	assert.Equal(t, 360, byID["mp4-360p"].Height)
	assert.Equal(t, "https://cdn.example/720.mp4", byID["mp4-720p"].URL)
	assert.Equal(t, "https://rumble.com/live-hls/test/playlist.m3u8", byID["hls-auto"].URL)
}

func TestParseFormatsTarHLS(t *testing.T) {
	video := &embedResponse{
		FPS: 25,
		UA: map[string]json.RawMessage{
			"tar":      json.RawMessage(`{"360":{"url":"https://cdn.example/360.tar?r_file=chunklist.m3u8&r_range=1-2","meta":{"h":360,"w":640,"bitrate":676,"size":100}},"720":{"url":"https://cdn.example/720.tar?r_file=chunklist.m3u8&r_range=3-4","meta":{"h":720,"w":1280,"bitrate":2140,"size":200}}}`),
			"timeline": json.RawMessage(`{"180":{"url":"https://cdn.example/preview.mp4","meta":{"h":180}}}`),
			"hls":      json.RawMessage(`{"auto":{"url":"https://rumble.com/hls-vod/token/playlist.m3u8"}}`),
			"audio":    json.RawMessage(`{"192":{"url":"https://cdn.example/audio.aac","meta":{"bitrate":192,"size":50}}}`),
		},
	}

	formats := parseFormats(video)
	byID := indexFormats(formats)
	require.Contains(t, byID, "hls-720p")
	require.Contains(t, byID, "hls-360p")
	assert.Equal(t, "https://cdn.example/720.tar?r_file=chunklist.m3u8&r_range=3-4", byID["hls-720p"].URL)
	assert.True(t, byID["hls-720p"].HasVideo)
	assert.True(t, byID["hls-720p"].HasAudio)
	assert.Equal(t, "mp4", byID["hls-720p"].Ext)
	assert.NotContains(t, byID, "hls-auto")
	assert.NotContains(t, byID, "timeline-180p")
	assert.NotContains(t, byID, "audio-192p")

	selected, err := format.Select("bv*+ba/best", formats)
	require.NoError(t, err)
	require.Len(t, selected, 1)
	assert.Equal(t, "hls-720p", selected[0].FormatID)
}

func indexFormats(formats []extractor.Format) map[string]extractor.Format {
	out := make(map[string]extractor.Format, len(formats))
	for _, f := range formats {
		out[f.FormatID] = f
	}
	return out
}

func TestExtractFromMockAPI(t *testing.T) {
	const embedJSON = `{
		"title":"Test Video",
		"duration":120,
		"pubDate":"2019-10-20T22:52:48+00:00",
		"fps":29.97,
		"author":{"name":"Channel","url":"https://rumble.com/c/Test"},
		"i":"https://cdn.example/thumb.jpg",
		"ua":{"mp4":{"480":{"url":"https://cdn.example/video.mp4","meta":{"bitrate":810,"size":1234,"w":854,"h":480}}}}
	}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/embedJS/u3/") {
			_, _ = w.Write([]byte(embedJSON))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	video, err := fetchEmbedJSON(t.Context(), srv.Client(), srv.URL+"/embedJS/u3/", "v5pv5f")
	require.NoError(t, err)
	assert.Equal(t, "Test Video", video.Title)

	formats := parseFormats(video)
	require.Len(t, formats, 1)
	assert.Equal(t, "mp4-480p", formats[0].FormatID)
}

func TestInlinePlayerJSON(t *testing.T) {
	const html = `<script>m.f["v7dzznq"]={"title":"Hello } world","duration":12,"ua":{"mp4":{"480":{"url":"https://cdn.example/v.mp4","meta":{"h":480,"w":854}}}},"author":{"name":"Chan"},loaded:h()};if(!m.k){}</script>`

	raw, err := inlinePlayerJSON([]byte(html), "v7dzznq")
	require.NoError(t, err)

	var video embedResponse
	require.NoError(t, json.Unmarshal(raw, &video))
	assert.Equal(t, "Hello } world", video.Title)
	assert.Equal(t, 12, video.Duration)

	formats := parseFormats(&video)
	require.Len(t, formats, 1)
	assert.Equal(t, "mp4-480p", formats[0].FormatID)
	assert.Equal(t, "https://cdn.example/v.mp4", formats[0].URL)
}

func TestInlinePlayerJSONMissing(t *testing.T) {
	_, err := inlinePlayerJSON([]byte(`m.f["other"]={}`), "v7dzznq")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no player JSON")
}

func TestVideoIDFromPageHTML(t *testing.T) {
	const pageHTML = `<html><body><script>Rumble("play", {"video":"vb0ofn"})</script></body></html>`
	id, ok := videoIDFromPageHTML([]byte(pageHTML))
	require.True(t, ok)
	assert.Equal(t, "vb0ofn", id)
}
