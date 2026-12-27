package artistgrid

import "testing"

func TestExtractTrackerID(t *testing.T) {
	id := "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQR"
	tests := map[string]string{
		"https://artistgrid.cx/view?id=" + id + "&artist=Destroy%20Lonely": id,
		"https://artistgrid.cx/view/" + id:                                 id,
		"https://docs.google.com/spreadsheets/d/" + id + "/edit#gid=0":     id,
		"/view?id=" + id:             id,
		id:                           id,
		"https://artistgrid.cx/view": "",
	}

	for input, want := range tests {
		if got := ExtractTrackerID(input); got != want {
			t.Fatalf("ExtractTrackerID(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestParseExtraCreditLabels(t *testing.T) {
	for _, extra := range []string{
		"(Without You) (Produced by Pat) (Featuring Jules)",
		"(Without You) (prod. Pat) (feat.Jules)",
		"(Without You) (prod Pat) (w/Jules)",
		"(Without You) (Prod: Pat) (Feat: Jules)",
		"(Without You) (Produced by: Pat) (Featuring: Jules)",
		"(Without You) (Prod.: Pat) (Ft.: Jules)",
		"(Without You) (Prod : Pat) (Feat : Jules)",
	} {
		producer, altTitle, featured := ParseExtra(extra)
		if producer != "Pat" || altTitle != "Without You" || len(featured) != 1 || featured[0] != "Jules" {
			t.Errorf("ParseExtra(%q) = %q, %q, %q", extra, producer, altTitle, featured)
		}
	}
}
