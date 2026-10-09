package postprocessor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tituscheng/ytgo/internal/extractor"
)

func TestFindFFmpeg(t *testing.T) {
	// Test with empty preferred path
	path := findFFmpeg("")
	if _, err := exec.LookPath("ffmpeg"); err == nil {
		assert.NotEmpty(t, path)
	} else {
		assert.Empty(t, path)
	}

	// Test with preferred path that doesn't exist and no system ffmpeg
	t.Setenv("PATH", "")
	assert.Empty(t, findFFmpeg("/nonexistent/ffmpeg"))
}

func TestMergerNoFFmpeg(t *testing.T) {
	t.Setenv("PATH", "")
	m := NewMerger("/nonexistent/ffmpeg")
	_, err := m.Run(context.Background(), []string{"a.mp4", "b.m4a"}, "out.mp4", "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "ffmpeg not found")
}

func TestMergerSingleInput(t *testing.T) {
	// If only one input, return it directly without calling ffmpeg
	m := NewMerger("ffmpeg")
	out, err := m.Run(context.Background(), []string{"only.mp4"}, "out.mp4", "")
	require.NoError(t, err)
	assert.Equal(t, "only.mp4", out)
}

func TestFFmpegBaseArgsQuiet(t *testing.T) {
	quiet := ffmpegBaseArgs(true)
	assert.Contains(t, quiet, "-nostats")
	assert.Contains(t, quiet, "error")

	verbose := ffmpegBaseArgs(false)
	assert.Contains(t, verbose, "-stats")
	assert.Contains(t, verbose, "warning")
}

func TestConverterNoFFmpeg(t *testing.T) {
	t.Setenv("PATH", "")
	c := NewConverter("/nonexistent/ffmpeg")
	_, err := c.ExtractAudio(context.Background(), "in.mp4", "mp3", "5")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "ffmpeg not found")
}

func TestEmbedderNoFFmpeg(t *testing.T) {
	t.Setenv("PATH", "")
	e := NewEmbedder("/nonexistent/ffmpeg")
	err := e.Run(context.Background(), "in.mp4", &extractor.VideoInfo{}, EmbedOptions{Metadata: true})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "ffmpeg not found")
}

func TestWriteChaptersMetadata(t *testing.T) {
	chapters := []extractor.Chapter{
		{Title: "Intro", StartTime: 0},
		{Title: "Main", StartTime: 60000000000}, // 1 minute in nanoseconds
	}
	path, err := writeChaptersMetadata(chapters)
	require.NoError(t, err)
	defer os.Remove(path)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	content := string(data)
	assert.Contains(t, content, ";FFMETADATA1")
	assert.Contains(t, content, "[CHAPTER]")
	assert.Contains(t, content, "title=Intro")
	assert.Contains(t, content, "title=Main")
}

func TestMergerWithMockFFmpeg(t *testing.T) {
	// Create a fake ffmpeg script that just copies the first input to output
	tmpDir := t.TempDir()
	ffmpegScript := filepath.Join(tmpDir, "ffmpeg")
	script := `#!/bin/sh
# Fake ffmpeg: just copy last argument from first -i argument
input=""
output=""
next=0
for arg in "$@"; do
    if [ "$arg" = "-i" ]; then
        next=1
        continue
    fi
    if [ "$next" = "1" ]; then
        input="$arg"
        next=0
    fi
    output="$arg"
done
cp "$input" "$output"
`
	require.NoError(t, os.WriteFile(ffmpegScript, []byte(script), 0755))

	m := NewMerger(ffmpegScript)

	// Create dummy input files
	input1 := filepath.Join(tmpDir, "video.mp4")
	input2 := filepath.Join(tmpDir, "audio.m4a")
	require.NoError(t, os.WriteFile(input1, []byte("video"), 0644))
	require.NoError(t, os.WriteFile(input2, []byte("audio"), 0644))

	output := filepath.Join(tmpDir, "merged.mp4")
	got, err := m.Run(context.Background(), []string{input1, input2}, output, "")
	require.NoError(t, err)
	assert.Equal(t, output, got)
	assert.FileExists(t, output)
}

func TestConverterWithMockFFmpeg(t *testing.T) {
	tmpDir := t.TempDir()
	ffmpegScript := filepath.Join(tmpDir, "ffmpeg")
	script := `#!/bin/sh
# Fake ffmpeg: just touch the output file
output=""
for arg in "$@"; do
    output="$arg"
done
touch "$output"
`
	require.NoError(t, os.WriteFile(ffmpegScript, []byte(script), 0755))

	c := NewConverter(ffmpegScript)
	input := filepath.Join(tmpDir, "input.mp4")
	require.NoError(t, os.WriteFile(input, []byte("video"), 0644))

	output, err := c.ExtractAudio(context.Background(), input, "mp3", "5")
	require.NoError(t, err)
	assert.FileExists(t, output)
	assert.Equal(t, ".mp3", filepath.Ext(output))
}

func TestEmbedderWithMockFFmpeg(t *testing.T) {
	tmpDir := t.TempDir()
	ffmpegScript := filepath.Join(tmpDir, "ffmpeg")
	script := `#!/bin/sh
# Fake ffmpeg: find the last argument that doesn't start with - and touch/copy it
output=""
for arg in "$@"; do
    case "$arg" in
        -*) ;;
        *) output="$arg" ;;
    esac
done
# Copy first input file to output
input=""
for arg in "$@"; do
    if [ "$arg" = "-i" ]; then
        next=1
        continue
    fi
    if [ "$next" = "1" ]; then
        input="$arg"
        next=0
    fi
done
if [ -n "$input" ] && [ -n "$output" ]; then
    cp "$input" "$output"
fi
`
	require.NoError(t, os.WriteFile(ffmpegScript, []byte(script), 0755))

	e := NewEmbedder(ffmpegScript)
	input := filepath.Join(tmpDir, "input.mp4")
	require.NoError(t, os.WriteFile(input, []byte("video"), 0644))

	info := &extractor.VideoInfo{
		Title:       "Test",
		Uploader:    "Uploader",
		Description: "Desc",
	}
	err := e.Run(context.Background(), input, info, EmbedOptions{Metadata: true})
	require.NoError(t, err)
}

// mockFFmpeg returns a fake ffmpeg script path that records its arguments to
// argsFile and then copies the first -i input to the output.
func mockFFmpeg(t *testing.T, tmpDir string) (ffmpegPath, argsFile string) {
	ffmpegPath = filepath.Join(tmpDir, "ffmpeg")
	argsFile = filepath.Join(tmpDir, "ffmpeg.args")
	script := "#!/bin/sh\n" +
		"echo \"$@\" > \"" + argsFile + "\"\n" +
		"input=\"\"\n" +
		"output=\"\"\n" +
		"next=0\n" +
		"for arg in \"$@\"; do\n" +
		"    if [ \"$arg\" = \"-i\" ]; then\n" +
		"        next=1\n" +
		"        continue\n" +
		"    fi\n" +
		"    if [ \"$next\" = \"1\" ]; then\n" +
		"        input=\"$arg\"\n" +
		"        next=0\n" +
		"    fi\n" +
		"    case \"$arg\" in\n" +
		"        -*) ;;\n" +
		"        *) output=\"$arg\" ;;\n" +
		"    esac\n" +
		"done\n" +
		"if [ -n \"$input\" ] && [ -n \"$output\" ]; then\n" +
		"    cp \"$input\" \"$output\"\n" +
		"fi\n"
	require.NoError(t, os.WriteFile(ffmpegPath, []byte(script), 0755))
	return ffmpegPath, argsFile
}

func readArgs(t *testing.T, argsFile string) string {
	data, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	return string(data)
}

func TestFFmpegArgPath(t *testing.T) {
	assert.Equal(t, "normal.mp4", ffmpegArgPath("normal.mp4"))
	assert.Equal(t, "/abs/path.mp4", ffmpegArgPath("/abs/path.mp4"))
	assert.Equal(t, "-", ffmpegArgPath("-"))
	assert.Equal(t, "", ffmpegArgPath(""))

	// Leading-dash relative paths must not be passed through unchanged.
	got := ffmpegArgPath("-Title [id].mp4")
	assert.NotEqual(t, "-Title [id].mp4", got)
	assert.False(t, strings.HasPrefix(got, "-"), "safe path must not start with '-'")
	assert.True(t, strings.HasSuffix(got, "-Title [id].mp4") || strings.Contains(got, "-Title [id].mp4"))
}

func TestMergerQuietUsesNoStats(t *testing.T) {
	tmpDir := t.TempDir()
	ffmpeg, argsFile := mockFFmpeg(t, tmpDir)

	input1 := filepath.Join(tmpDir, "video.mp4")
	input2 := filepath.Join(tmpDir, "audio.m4a")
	require.NoError(t, os.WriteFile(input1, []byte("video"), 0644))
	require.NoError(t, os.WriteFile(input2, []byte("audio"), 0644))

	m := NewMerger(ffmpeg)
	m.Quiet = true
	output := filepath.Join(tmpDir, "merged.mp4")
	_, err := m.Run(context.Background(), []string{input1, input2}, output, "")
	require.NoError(t, err)

	args := readArgs(t, argsFile)
	assert.Contains(t, args, "-nostats")
	assert.Contains(t, args, "error")
	assert.NotContains(t, args, "-stats")
}

func TestMergerLeadingDashOutputPath(t *testing.T) {
	// Custom -o templates (or pre-fix leftovers) can still produce a
	// relative path starting with "-". Merger must pass a safe argv to ffmpeg.
	tmpDir := t.TempDir()
	ffmpeg, argsFile := mockFFmpeg(t, tmpDir)

	input1 := filepath.Join(tmpDir, "video.mp4")
	input2 := filepath.Join(tmpDir, "audio.m4a")
	require.NoError(t, os.WriteFile(input1, []byte("video"), 0644))
	require.NoError(t, os.WriteFile(input2, []byte("audio"), 0644))

	// Run from tmpDir so relative dash-leading names resolve cleanly.
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(tmpDir))
	t.Cleanup(func() { _ = os.Chdir(cwd) })

	m := NewMerger(ffmpeg)
	m.Quiet = true
	_, err = m.Run(context.Background(), []string{"video.mp4", "audio.m4a"}, "-Dash Title [id].mp4", "")
	require.NoError(t, err)

	args := readArgs(t, argsFile)
	// The raw relative form must not appear as a bare argv starting with "-".
	// mockFFmpeg joins args with spaces, so look for a safe absolute form.
	assert.NotContains(t, " "+args, " -Dash Title [id].mp4")
	assert.Contains(t, args, "Dash Title [id].mp4")
}

func TestMergerAutoFastStart_MP4(t *testing.T) {
	tmpDir := t.TempDir()
	ffmpeg, argsFile := mockFFmpeg(t, tmpDir)

	input1 := filepath.Join(tmpDir, "video.mp4")
	input2 := filepath.Join(tmpDir, "audio.m4a")
	require.NoError(t, os.WriteFile(input1, []byte("video"), 0644))
	require.NoError(t, os.WriteFile(input2, []byte("audio"), 0644))

	m := NewMerger(ffmpeg)
	output := filepath.Join(tmpDir, "merged.mp4")
	_, err := m.Run(context.Background(), []string{input1, input2}, output, "")
	require.NoError(t, err)

	args := readArgs(t, argsFile)
	assert.Contains(t, args, "-movflags")
	assert.Contains(t, args, "+faststart")
}

func TestMergerAutoFastStart_WEBM(t *testing.T) {
	tmpDir := t.TempDir()
	ffmpeg, argsFile := mockFFmpeg(t, tmpDir)

	input1 := filepath.Join(tmpDir, "video.webm")
	input2 := filepath.Join(tmpDir, "audio.webm")
	require.NoError(t, os.WriteFile(input1, []byte("video"), 0644))
	require.NoError(t, os.WriteFile(input2, []byte("audio"), 0644))

	m := NewMerger(ffmpeg)
	output := filepath.Join(tmpDir, "merged.webm")
	_, err := m.Run(context.Background(), []string{input1, input2}, output, "")
	require.NoError(t, err)

	args := readArgs(t, argsFile)
	assert.NotContains(t, args, "-movflags")
}

func TestConverterAutoFastStart_M4A(t *testing.T) {
	tmpDir := t.TempDir()
	ffmpeg, argsFile := mockFFmpeg(t, tmpDir)

	input := filepath.Join(tmpDir, "input.mp4")
	require.NoError(t, os.WriteFile(input, []byte("video"), 0644))

	c := NewConverter(ffmpeg)
	_, err := c.ExtractAudio(context.Background(), input, "m4a", "5")
	require.NoError(t, err)

	args := readArgs(t, argsFile)
	assert.Contains(t, args, "-movflags")
	assert.Contains(t, args, "+faststart")
}

func TestConverterSameInputOutput(t *testing.T) {
	tmpDir := t.TempDir()
	ffmpeg, argsFile := mockFFmpeg(t, tmpDir)

	input := filepath.Join(tmpDir, "input.m4a")
	require.NoError(t, os.WriteFile(input, []byte("audio"), 0644))

	c := NewConverter(ffmpeg)
	got, err := c.ExtractAudio(context.Background(), input, "m4a", "5")
	require.NoError(t, err)
	assert.Equal(t, input, got)
	assert.FileExists(t, input)

	args := readArgs(t, argsFile)
	assert.Contains(t, args, filepath.Join(tmpDir, "input.m4a.tmp"))
}

func TestConverterBestPreservesContainer(t *testing.T) {
	tmpDir := t.TempDir()
	ffmpeg, argsFile := mockFFmpeg(t, tmpDir)

	input := filepath.Join(tmpDir, "input.webm")
	require.NoError(t, os.WriteFile(input, []byte("audio"), 0644))

	c := NewConverter(ffmpeg)
	got, err := c.ExtractAudio(context.Background(), input, "best", "5")
	require.NoError(t, err)
	assert.Equal(t, input, got)

	args := readArgs(t, argsFile)
	assert.Contains(t, args, filepath.Join(tmpDir, "input.webm.tmp"))
	assert.Contains(t, args, "-c:a copy")
	assert.NotContains(t, args, "-movflags")
}

func TestConverterAutoFastStart_MP3(t *testing.T) {
	tmpDir := t.TempDir()
	ffmpeg, argsFile := mockFFmpeg(t, tmpDir)

	input := filepath.Join(tmpDir, "input.mp4")
	require.NoError(t, os.WriteFile(input, []byte("video"), 0644))

	c := NewConverter(ffmpeg)
	_, err := c.ExtractAudio(context.Background(), input, "mp3", "5")
	require.NoError(t, err)

	args := readArgs(t, argsFile)
	assert.NotContains(t, args, "-movflags")
}

func TestSubtitleCodec(t *testing.T) {
	srt := []SubtitleFile{{Path: "a.en.srt", Language: "en"}}
	vtt := []SubtitleFile{{Path: "a.en.vtt", Language: "en"}}
	tests := []struct {
		container string
		files     []SubtitleFile
		want      string
	}{
		{"v.mp4", srt, "mov_text"},
		{"v.m4v", srt, "mov_text"},
		{"v.mov", srt, "mov_text"},
		{"v.m4a", srt, "mov_text"},
		{"v.webm", srt, "webvtt"},
		{"v.mkv", srt, "srt"},
		{"v.mkv", vtt, "webvtt"},
		{"v.ogg", vtt, "webvtt"},
	}
	for _, tt := range tests {
		t.Run(tt.container+"/"+tt.want, func(t *testing.T) {
			assert.Equal(t, tt.want, subtitleCodec(tt.container, tt.files))
		})
	}
}

func TestEmbedderMapsChaptersAndSubtitles(t *testing.T) {
	videoBody := []byte("video")
	subBody := []byte("1\n00:00:00,000 --> 00:00:01,000\nHi\n")
	chapters := []extractor.Chapter{
		{Title: "Intro", StartTime: 0},
		{Title: "Next", StartTime: time.Second},
	}

	t.Run("thumbnail chapters and subtitle", func(t *testing.T) {
		tmpDir := t.TempDir()
		ffmpeg, argsFile := recordFFmpeg(t, tmpDir)
		thumb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("jpeg"))
		}))
		t.Cleanup(thumb.Close)

		video := filepath.Join(tmpDir, "input.mp4")
		sub := filepath.Join(tmpDir, "input.en.srt")
		require.NoError(t, os.WriteFile(video, videoBody, 0644))
		require.NoError(t, os.WriteFile(sub, subBody, 0644))

		e := NewEmbedder(ffmpeg)
		info := &extractor.VideoInfo{
			Title:      "Test",
			Thumbnails: []extractor.Thumbnail{{URL: thumb.URL, Width: 10, Height: 10}},
			Chapters:   chapters,
		}
		err := e.Run(context.Background(), video, info, EmbedOptions{
			Thumbnail:     true,
			Chapters:      true,
			SubtitleFiles: []SubtitleFile{{Path: sub, Language: "en"}},
		})
		require.NoError(t, err)

		args := readArgv(t, argsFile)
		inputs := flagValues(args, "-i")
		require.Len(t, inputs, 4)
		assert.Equal(t, video, inputs[0])
		assert.Contains(t, filepath.Base(inputs[1]), "thumb-")
		assert.Contains(t, filepath.Base(inputs[2]), "chapters-")
		assert.Equal(t, sub, inputs[3])
		assert.Equal(t, "2", mustFlag(t, args, "-map_metadata"))
		assert.Equal(t, []string{"0", "1", "3"}, flagValues(args, "-map"))
		assert.Equal(t, "attached_pic", mustFlag(t, args, "-disposition:v:1"))
		assert.Equal(t, "mov_text", mustFlag(t, args, "-c:s"))
		assert.Equal(t, "language=en", mustFlag(t, args, "-metadata:s:s:0"))
		assert.Less(t, indexOfArg(args, "-c"), indexOfArg(args, "-c:s"))
		assert.Equal(t, 1, countArg(args, "-c"))
	})

	t.Run("thumbnail only", func(t *testing.T) {
		tmpDir := t.TempDir()
		ffmpeg, argsFile := recordFFmpeg(t, tmpDir)
		thumb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("jpeg"))
		}))
		t.Cleanup(thumb.Close)

		video := filepath.Join(tmpDir, "input.mp4")
		require.NoError(t, os.WriteFile(video, videoBody, 0644))
		e := NewEmbedder(ffmpeg)
		info := &extractor.VideoInfo{
			Thumbnails: []extractor.Thumbnail{{URL: thumb.URL, Width: 8, Height: 8}},
		}
		require.NoError(t, e.Run(context.Background(), video, info, EmbedOptions{Thumbnail: true}))

		args := readArgv(t, argsFile)
		assert.Equal(t, []string{"0", "1"}, flagValues(args, "-map"))
		assert.Equal(t, "attached_pic", mustFlag(t, args, "-disposition:v:1"))
		assert.Equal(t, 1, countArg(args, "-c"))
		assert.NotContains(t, args, "-map_metadata")
		assert.NotContains(t, args, "-c:s")
	})

	t.Run("chapters without thumbnail stay input 1", func(t *testing.T) {
		tmpDir := t.TempDir()
		ffmpeg, argsFile := recordFFmpeg(t, tmpDir)
		video := filepath.Join(tmpDir, "input.mp4")
		require.NoError(t, os.WriteFile(video, videoBody, 0644))
		e := NewEmbedder(ffmpeg)
		info := &extractor.VideoInfo{Chapters: chapters}
		require.NoError(t, e.Run(context.Background(), video, info, EmbedOptions{Chapters: true}))

		args := readArgv(t, argsFile)
		assert.Equal(t, "1", mustFlag(t, args, "-map_metadata"))
		assert.Empty(t, flagValues(args, "-map"))
	})

	t.Run("failed thumbnail keeps chapter input", func(t *testing.T) {
		tmpDir := t.TempDir()
		ffmpeg, argsFile := recordFFmpeg(t, tmpDir)
		thumb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "no", http.StatusNotFound)
		}))
		t.Cleanup(thumb.Close)

		video := filepath.Join(tmpDir, "input.mp4")
		require.NoError(t, os.WriteFile(video, videoBody, 0644))
		e := NewEmbedder(ffmpeg)
		info := &extractor.VideoInfo{
			Thumbnails: []extractor.Thumbnail{{URL: thumb.URL, Width: 8, Height: 8}},
			Chapters:   chapters,
		}
		require.NoError(t, e.Run(context.Background(), video, info, EmbedOptions{
			Thumbnail: true,
			Chapters:  true,
		}))

		args := readArgv(t, argsFile)
		inputs := flagValues(args, "-i")
		require.Len(t, inputs, 2)
		assert.Equal(t, "1", mustFlag(t, args, "-map_metadata"))
		assert.Empty(t, flagValues(args, "-map"))
	})
}

func recordFFmpeg(t *testing.T, tmpDir string) (ffmpegPath, argsFile string) {
	t.Helper()
	ffmpegPath = filepath.Join(tmpDir, "ffmpeg")
	argsFile = filepath.Join(tmpDir, "ffmpeg.args")
	script := "#!/bin/sh\n" +
		": > \"" + argsFile + "\"\n" +
		"for arg in \"$@\"; do\n" +
		"  printf '%s\\n' \"$arg\" >> \"" + argsFile + "\"\n" +
		"done\n" +
		"input=\"\"\n" +
		"output=\"\"\n" +
		"next=0\n" +
		"for arg in \"$@\"; do\n" +
		"    if [ \"$arg\" = \"-i\" ]; then\n" +
		"        next=1\n" +
		"        continue\n" +
		"    fi\n" +
		"    if [ \"$next\" = \"1\" ]; then\n" +
		"        if [ -z \"$input\" ]; then\n" +
		"            input=\"$arg\"\n" +
		"        fi\n" +
		"        next=0\n" +
		"    fi\n" +
		"    case \"$arg\" in\n" +
		"        -*) ;;\n" +
		"        *) output=\"$arg\" ;;\n" +
		"    esac\n" +
		"done\n" +
		"if [ -n \"$input\" ] && [ -n \"$output\" ]; then\n" +
		"    cp \"$input\" \"$output\"\n" +
		"fi\n"
	require.NoError(t, os.WriteFile(ffmpegPath, []byte(script), 0755))
	return ffmpegPath, argsFile
}

func readArgv(t *testing.T, argsFile string) []string {
	t.Helper()
	data, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	text := strings.TrimRight(string(data), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func flagValues(args []string, flag string) []string {
	var out []string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			out = append(out, args[i+1])
			i++
		}
	}
	return out
}

func mustFlag(t *testing.T, args []string, flag string) string {
	t.Helper()
	vals := flagValues(args, flag)
	require.NotEmpty(t, vals, flag)
	return vals[0]
}

func indexOfArg(args []string, want string) int {
	for i, arg := range args {
		if arg == want {
			return i
		}
	}
	return -1
}

func countArg(args []string, want string) int {
	n := 0
	for _, arg := range args {
		if arg == want {
			n++
		}
	}
	return n
}

func TestEmbedderAutoFastStart_MP4(t *testing.T) {
	tmpDir := t.TempDir()
	ffmpeg, argsFile := mockFFmpeg(t, tmpDir)

	input := filepath.Join(tmpDir, "input.mp4")
	require.NoError(t, os.WriteFile(input, []byte("video"), 0644))

	e := NewEmbedder(ffmpeg)
	info := &extractor.VideoInfo{Title: "Test"}
	err := e.Run(context.Background(), input, info, EmbedOptions{Metadata: true})
	require.NoError(t, err)

	args := readArgs(t, argsFile)
	assert.Contains(t, args, "-movflags")
	assert.Contains(t, args, "+faststart")
}

func TestMergerRealFFmpegLeadingDashTitle(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	tmpDir := t.TempDir()
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(tmpDir))
	t.Cleanup(func() { _ = os.Chdir(cwd) })

	// Tiny real media
	run := func(args ...string) {
		cmd := exec.Command("ffmpeg", append([]string{"-y", "-hide_banner", "-loglevel", "error"}, args...)...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	run("-f", "lavfi", "-i", "color=c=black:s=320x240:d=0.5", "-c:v", "libx264", "-pix_fmt", "yuv420p", "v.mp4")
	run("-f", "lavfi", "-i", "sine=frequency=440:duration=0.5", "-c:a", "aac", "a.m4a")

	// Pre-sanitize-style broken name (what used to be written to disk)
	badOut := "-I Wouldn't Deny Him-- Following [fZHouoxG644].mp4"
	m := NewMerger("ffmpeg")
	m.Quiet = true
	got, err := m.Run(context.Background(), []string{"v.mp4", "a.m4a"}, badOut, "")
	require.NoError(t, err)
	assert.Equal(t, badOut, got)
	st, err := os.Stat(got)
	require.NoError(t, err)
	assert.Greater(t, st.Size(), int64(0))
}
