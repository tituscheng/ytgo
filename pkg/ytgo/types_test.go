package ytgo

import (
	"encoding/json"
	"testing"
	"time"
)

func TestProgressFraction(t *testing.T) {
	tests := []struct {
		name string
		p    Progress
		want float64
	}{
		{"zero", Progress{Cur: 0, Tot: 1000}, 0},
		{"half", Progress{Cur: 500, Tot: 1000}, 0.5},
		{"complete", Progress{Cur: 1000, Tot: 1000}, 1},
		{"unknown total", Progress{Cur: 500, Tot: 0}, -1},
		{"negative total", Progress{Cur: 500, Tot: -1}, -1},
		{"overshoot clamped", Progress{Cur: 1200, Tot: 1000}, 1},
		{"overall preferred", Progress{Cur: 0, Tot: 1000, Overall: 0.94, HasOverall: true}, 0.94},
		{"overall unknown", Progress{Cur: 10, Tot: 100, Overall: -1, HasOverall: true}, -1},
		{"overall clamped", Progress{Cur: 1, Tot: 1, Overall: 1.2, HasOverall: true}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.p.Fraction()
			if got != tt.want {
				t.Errorf("Fraction() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestVideoInfoDurationJSONSeconds(t *testing.T) {
	info := VideoInfo{ID: "x", Title: "t", Duration: 3 * time.Minute}
	data, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if raw["duration"] != 180.0 {
		t.Fatalf("duration = %v, want 180 seconds", raw["duration"])
	}
	var back VideoInfo
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if back.Duration != 3*time.Minute {
		t.Fatalf("round-trip duration = %v", back.Duration)
	}
}

func TestPlaylistReportErr(t *testing.T) {
	if err := (*PlaylistReport)(nil).Err(); err != nil {
		t.Fatalf("nil report: %v", err)
	}
	if err := (&PlaylistReport{Total: 3}).Err(); err != nil {
		t.Fatalf("no failures: %v", err)
	}
	err := (&PlaylistReport{
		Total:  3,
		Failed: []DownloadFailure{{Error: "a"}, {Error: "b"}},
	}).Err()
	if err == nil {
		t.Fatal("expected error")
	}
	if err.Error() != "playlist: 2 of 3 items failed" {
		t.Fatalf("Err() = %q", err.Error())
	}
}
