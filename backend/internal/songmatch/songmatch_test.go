package songmatch

import "testing"

func TestSame(t *testing.T) {
	t.Parallel()

	type song struct{ title, artist string }
	for _, tt := range []struct {
		a, b song
		want bool
	}{
		{song{"Song", "Artist"}, song{"SONG!", "ARTIST"}, true},
		{song{"Song - 2011 Remaster", "Artist"}, song{"Song [Explicit]", "Artist"}, true},
		{song{"Song (prod. Producer)", "Artist"}, song{"Song", "Artist"}, true},
		{song{"Song (Live)", "Artist"}, song{"Song - Live", "Artist"}, true},
		{song{"Beyonc\u00e9", "Artist"}, song{"Beyonce\u0301", "Artist"}, true},
		{song{"\u6b4c\uff08Live\uff09", "Artist"}, song{"\u6b4c (Live)", "Artist"}, true},

		// Guests are credited in either place, and in any order.
		{song{"Levitating (feat. DaBaby)", "Dua Lipa"}, song{"Levitating", "Dua Lipa & DaBaby"}, true},
		{song{"Song feat. Guest [Remastered 2019]", "Artist"}, song{"Song", "Artist ft. Guest"}, true},
		{song{"Song featuring Guest", "Artist"}, song{"Song (ft Guest)", "Artist, Guest"}, true},
		{song{"Song (with Guest)", "Artist"}, song{"Song", "Guest x Artist"}, true},
		{song{"Song", "Metro Boomin, The Weeknd & 21 Savage"}, song{"Song", "The Weeknd, 21 Savage, Metro Boomin"}, true},
		{song{"Song", "Tyler, The Creator"}, song{"Song", "Tyler, The Creator"}, true},
		{song{"Song", "Florence + The Machine"}, song{"Song", "Florence and the Machine"}, true},
		{song{"Song", "Lil Nas X"}, song{"Song", "Lil Nas X"}, true},
		{song{"Song", "The Beatles"}, song{"Song", "Beatles"}, true},

		// Both last 3:23, with different lyrics.
		{song{"Levitating", "Dua Lipa"}, song{"Levitating", "Dua Lipa & DaBaby"}, false},
		{song{"Levitating", "Dua Lipa"}, song{"Levitating (feat. DaBaby)", "Dua Lipa"}, false},
		{song{"Song", "Drake & Future"}, song{"Song", "Drake & Rihanna"}, false},
		{song{"Song", "Simon & Garfunkel"}, song{"Song", "Simon"}, false},
		{song{"Song", "AC/DC"}, song{"Song", "DC"}, false},
		{song{"Song", "Queen"}, song{"Song", "Queens of the Stone Age"}, false},
		{song{"Song", "Queen"}, song{"Song", "Queen Latifah"}, false},

		{song{"Song", "Artist"}, song{"Another Song", "Artist"}, false},
		{song{"Song", "Artist"}, song{"Song (Instrumental)", "Artist"}, false},
		{song{"Song", "Artist"}, song{"Song (Live)", "Artist"}, false},
		{song{"Song", "Artist"}, song{"Song (Mixed)", "Artist"}, false},
		{song{"Song", "Artist"}, song{"Song - Remix", "Artist"}, false},
		{song{"Song", "Artist"}, song{"Song (Taylor's Version)", "Artist"}, false},
		{song{"Song", "Artist"}, song{"Song (Live / Remastered 2011)", "Artist"}, false},
		{song{"Song", "Artist"}, song{"Song [V2]", "Artist"}, false},

		// A credit doesn't hide what follows it.
		{song{"Song", "Artist & Guest"}, song{"Song (feat. Guest) [Live]", "Artist"}, false},
		{song{"Song", "Artist & Guest"}, song{"Song feat. Guest - Instrumental", "Artist"}, false},
		{song{"Song", "Artist & Guest"}, song{"Song ft. Guest - Live", "Artist"}, false},
		{song{"Song", "Artist & Guest"}, song{"Song - feat. Guest - Radio Edit", "Artist"}, false},
		{song{"Song", "Artist & Guest"}, song{"Song (feat. Guest - Remix)", "Artist"}, false},
		{song{"Song", "Artist & Guest"}, song{"Song (feat. Guest [Live])", "Artist"}, false},
		{song{"Song", "Artist & Guest"}, song{"Song feat. Guest Live", "Artist"}, false},
		{song{"Song", "Artist & Guest"}, song{"Song (feat. Guest, Acoustic)", "Artist"}, false},

		{song{"", ""}, song{"", ""}, false},
		{song{"", "Artist"}, song{"!!!", "Artist"}, false},
		{song{"Song", ""}, song{"Song", "!!!"}, false},
		{song{"Song (feat. Guest)", ""}, song{"Song", "Guest"}, false},
	} {
		if got := Same(tt.a.title, tt.a.artist, tt.b.title, tt.b.artist); got != tt.want {
			t.Errorf("%q, %q: same = %v, want %v", tt.a, tt.b, got, tt.want)
		}
		if got := Same(tt.b.title, tt.b.artist, tt.a.title, tt.a.artist); got != tt.want {
			t.Errorf("%q, %q: same = %v, want %v", tt.b, tt.a, got, tt.want)
		}
	}
}

func TestNamed(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		title, artist string
		want          bool
	}{
		{"Song", "Artist", true},
		{"22", "Artist", true},
		{"Track of Time", "Artist", true},
		{"Unknown Pleasures", "Artist", true},
		{"Song", "The Unknown", true},
		{"Song", "", false},
		{"", "Artist", false},
		{"Track 01", "Artist", false},
		{"Track07", "Artist", false},
		{"Audio Track 3", "Artist", false},
		{"Untitled", "Artist", false},
		{"Song", "Unknown Artist", false},
		{"Song", "<Unknown>", false},
		{"Song", "Various Artists", false},
	} {
		if got := Named(tt.title, tt.artist); got != tt.want {
			t.Errorf("Named(%q, %q) = %v, want %v", tt.title, tt.artist, got, tt.want)
		}
	}
}
