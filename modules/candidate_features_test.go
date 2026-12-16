package modules

import "testing"

func TestDimensionHintPx(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want int
		ok   bool
	}{
		{"wikipedia thumb", "https://upload.wikimedia.org/thumb/a/ab/Foo.png/20px-Foo.png", 20, true},
		{"icon directory", "https://cdn.test/icons/16px/star.png", 16, true},
		{"width query", "https://img.test/photo.jpg?width=800", 800, true},
		{"height query", "https://img.test/photo.jpg?height=64", 64, true},
		{"size query", "https://img.test/avatar?size=32", 32, true},
		{"largest of several wins", "https://cdn.test/thumb/20px-x/150px-x.png", 150, true},
		{"no hint at all", "https://img.test/hero.jpg", 0, false},

		// Ambiguous parameter names and implausible values are not sizes.
		{"w is not a width", "https://img.test/x.png?w=a1b2c3d4", 0, false},
		{"s is not a size", "https://img.test/x.png?s=96", 0, false},
		{"h is not a height", "https://img.test/x.png?h=12", 0, false},
		{"implausibly large value ignored", "https://img.test/x.png?width=1700000000", 0, false},
		{"zero is not a size", "https://img.test/x.png?width=0", 0, false},
		{"negative is not a size", "https://img.test/x.png?width=-20", 0, false},

		// A hash is not a dimension: the regex needs a delimiter and "px".
		{"fingerprint not read as pixels", "https://cdn.test/a/9f3c2100px.png", 0, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := dimensionHintPx(c.url)
			if ok != c.ok || got != c.want {
				t.Errorf("dimensionHintPx(%q) = (%d, %v), want (%d, %v)",
					c.url, got, ok, c.want, c.ok)
			}
		})
	}
}

// Without the leading-delimiter anchor, a hash ending in digits followed by
// "px" would be read as a dimension.
func TestDimensionHintRequiresDelimiter(t *testing.T) {
	if _, ok := dimensionHintPx("https://cdn.test/bundle-a1b2c3d4100px_x.png"); ok {
		t.Error("digits inside a fingerprint token must not read as a dimension")
	}
	if got, ok := dimensionHintPx("https://cdn.test/bundle-100px_x.png"); !ok || got != 100 {
		t.Errorf("a delimited token should parse, got (%d, %v)", got, ok)
	}
}

func TestParseDimensionAttr(t *testing.T) {
	cases := map[string]int{
		"16":     16,
		" 24 ":   24,
		"100px":  100,
		"50%":    0, // relative to a viewport the crawler does not have
		"":       0,
		"auto":   0,
		"0":      0,
		"999999": 0, // outside the plausibility bound
		"-10":    0,
	}

	for raw, want := range cases {
		if got := parseDimensionAttr(raw); got != want {
			t.Errorf("parseDimensionAttr(%q) = %d, want %d", raw, got, want)
		}
	}
}

// Markup beats the URL: width="200" on a file called 16px-x.png is a statement
// about what the page renders; the filename is an inference about the asset.
func TestIsTinyImageEvidenceLadder(t *testing.T) {
	cases := []struct {
		name      string
		candidate FetchCandidate
		want      bool
	}{
		{
			name:      "declared tiny",
			candidate: FetchCandidate{Kind: CandidateImage, URL: "https://i.test/x.png", WidthAttr: 16, HeightAttr: 16},
			want:      true,
		},
		{
			name:      "declared large",
			candidate: FetchCandidate{Kind: CandidateImage, URL: "https://i.test/x.png", WidthAttr: 800, HeightAttr: 600},
			want:      false,
		},
		{
			name:      "attributes override a tiny URL hint",
			candidate: FetchCandidate{Kind: CandidateImage, URL: "https://i.test/16px-x.png", WidthAttr: 200, HeightAttr: 200},
			want:      false,
		},
		{
			name:      "url hint used when attributes absent",
			candidate: FetchCandidate{Kind: CandidateImage, URL: "https://i.test/16px-x.png"},
			want:      true,
		},
		{
			// A 900x12 divider is as unreadable as a 12x900 one, so the smaller
			// dimension decides.
			name:      "one tiny dimension is enough",
			candidate: FetchCandidate{Kind: CandidateImage, URL: "https://i.test/x.png", WidthAttr: 900, HeightAttr: 12},
			want:      true,
		},
		{
			name:      "no evidence is not evidence of smallness",
			candidate: FetchCandidate{Kind: CandidateImage, URL: "https://i.test/hero.jpg"},
			want:      false,
		},
		{
			name:      "only images are judged",
			candidate: FetchCandidate{Kind: CandidateScript, URL: "https://i.test/16px-x.js", WidthAttr: 4},
			want:      false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isTinyImage(c.candidate); got != c.want {
				t.Errorf("isTinyImage = %v, want %v", got, c.want)
			}
		})
	}
}

// The classifiers key off more than kind and goal, so the extra axes get their
// own assertions; TestIsResourceImportantGating passes a bare candidate.
func TestClassifiersUseCandidateEvidence(t *testing.T) {
	visual := GoalSet{GoalVisual: true}

	t.Run("image size", func(t *testing.T) {
		tiny := FetchCandidate{Kind: CandidateImage, URL: "https://i.test/x.png",
			InitiatorURL: "https://a.test/", WidthAttr: 12, HeightAttr: 12}
		big := FetchCandidate{Kind: CandidateImage, URL: "https://i.test/x.png",
			InitiatorURL: "https://a.test/", WidthAttr: 640, HeightAttr: 480}

		if IsResourceImportant(tiny, visual) {
			t.Error("a 12x12 image should not be kept for a visual goal")
		}
		if !IsResourceImportant(big, visual) {
			t.Error("a 640x480 image should be kept for a visual goal")
		}
	})

	// The font and media classifiers deliberately ignore party: publishers
	// often serve assets from a separate registrable domain, as here.
	t.Run("font and media ignore party", func(t *testing.T) {
		for _, kind := range []CandidateKind{CandidateFont, CandidateMedia} {
			crossSite := FetchCandidate{Kind: kind,
				URL: "https://static.files.bbci.co.uk/asset", InitiatorURL: "https://www.bbc.co.uk/"}
			if !IsResourceImportant(crossSite, visual) {
				t.Errorf("%s: a separate asset domain is not grounds to drop", kind)
			}
		}
	})
}

// Image CDNs commonly name renditions WxH rather than with a px suffix. Both
// forms are needed, and a bare numeric segment must stay unmatched.
func TestDimensionHintPairForm(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want int
		ok   bool
	}{
		{"square rendition", "https://ichef.test/ace/standard/160x160/live/x.jpg", 160, true},
		{"landscape uses the smaller side", "https://ichef.test/480x270/x.jpg", 270, true},
		{"tiny rendition", "https://ichef.test/16x16/x.png", 16, true},
		{"wide divider judged on its height", "https://ichef.test/900x12/x.png", 12, true},
		{"bare numeric segment is not a size", "https://ichef.test/ace/standard/1008/live/x.jpg", 0, false},
		{"a year is not a size", "https://blog.test/2024/11/photo.jpg", 0, false},
		{"largest pair wins across hints", "https://ichef.test/16x16/400x400/x.png", 400, true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := dimensionHintPx(c.url)
			if ok != c.ok || got != c.want {
				t.Errorf("dimensionHintPx(%q) = (%d, %v), want (%d, %v)",
					c.url, got, ok, c.want, c.ok)
			}
		})
	}
}
