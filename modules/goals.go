package modules

import (
	"net/url"
	"path"
	"strings"
)

// Goal identifies one of the four archival-fidelity goals a crawl can
// target. Any combination may be active at once, via GoalSet.
type Goal string

// The goals, named as they are written in a job's goals: field and on the
// --goals flag.
const (
	GoalVisual      Goal = "visual"
	GoalTextual     Goal = "textual"
	GoalInteractive Goal = "interactive"
	GoalStructural  Goal = "structural"
)

// GoalSet is the active combination of goals for a crawl or seed. A nil or
// empty set means no goals were specified, and everything is fetched.
type GoalSet map[Goal]bool

// Has reports whether goal is active in g; a nil set has no active goals.
func (g GoalSet) Has(goal Goal) bool {
	return g != nil && g[goal]
}

// ParseGoals converts goal-name tokens (from YAML or a split --goals flag)
// into a GoalSet. Unknown tokens are ignored; in particular "" (from
// splitting an unset flag) must not become a key, or the empty set would no
// longer mean "fetch everything".
func ParseGoals(tokens []string) GoalSet {
	set := make(GoalSet)
	for _, tok := range tokens {
		g := Goal(strings.ToLower(strings.TrimSpace(tok)))
		switch g {
		case GoalVisual, GoalTextual, GoalInteractive, GoalStructural:
			set[g] = true
		}
	}
	return set
}

// inferCandidateKind guesses a kind from the URL's extension, for candidates
// that arrive without one (e.g. JS-discovered URLs). URLs without a
// recognised extension get CandidateOther. inferCSSCandidateKind in
// css_parser.go is a deliberately narrower variant for stylesheets.
func inferCandidateKind(rawURL string) CandidateKind {
	u, err := url.Parse(rawURL)
	if err != nil {
		return CandidateOther
	}

	switch strings.ToLower(path.Ext(u.Path)) {
	case ".js", ".mjs", ".cjs":
		return CandidateScript
	case ".css":
		return CandidateStylesheet
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".svg", ".ico", ".bmp":
		return CandidateImage
	case ".woff", ".woff2", ".ttf", ".otf", ".eot":
		return CandidateFont
	// Keep in step with embeddedMediaURLPattern in html_parser.go.
	case ".mp4", ".m4v", ".mov", ".webm", ".mkv",
		".mp3", ".m4a", ".aac", ".wav", ".ogg", ".oga", ".flac",
		".m3u8", ".mpd":
		return CandidateMedia
	case ".vtt", ".srt":
		return CandidateSubtitle
	default:
		return CandidateOther
	}
}

// resourceClassifiers maps each resource kind to a function deciding whether
// a candidate of that kind serves the active goals. Most are static
// kind-to-goal mappings; the image classifier also weighs the candidate's
// declared size. One function per kind leaves room for richer classifiers.
var resourceClassifiers = map[CandidateKind]func(FetchCandidate, GoalSet) bool{
	CandidateScript:     classifyScriptImportancePrefetch,
	CandidateStylesheet: classifyStylesheetImportance,
	CandidateImage:      classifyImageImportance,
	CandidateMedia:      classifyMediaImportance,
	CandidateFont:       classifyFontImportance,
	CandidateSubtitle:   classifySubtitleImportance,
	CandidateLink:       classifyLinkImportance,
	CandidateFrame:      classifyFrameImportance,
	CandidateForm:       classifyFormImportance,
	CandidatePage:       classifyPageImportance,
	CandidateOther:      classifyOtherImportance,
}

// IsResourceImportant reports whether candidate is worth fetching for the
// active goals. Empty goals fetch everything; a kind with no classifier is
// dropped.
func IsResourceImportant(candidate FetchCandidate, goals GoalSet) bool {
	if len(goals) == 0 {
		return true
	}

	classify, ok := resourceClassifiers[candidate.Kind]
	if !ok {
		return false
	}

	return classify(candidate, goals)
}

// Scripts are always fetched; whether they matter is only known after
// running them (see FilterPostparse).
func classifyScriptImportancePrefetch(candidate FetchCandidate, goals GoalSet) bool {
	return true
}

// Stylesheets serve visual and structural goals.
func classifyStylesheetImportance(candidate FetchCandidate, goals GoalSet) bool {
	return goals.Has(GoalVisual) || goals.Has(GoalStructural)
}

// Images serve the visual goal, unless the page marks them as tiny (icons,
// spacers, tracking pixels); see isTinyImage.
func classifyImageImportance(candidate FetchCandidate, goals GoalSet) bool {
	if !goals.Has(GoalVisual) {
		return false
	}
	return !isTinyImage(candidate)
}

// Media serves visual and interactive goals. It is not filtered by party
// because sites often serve their own media from a separate asset domain.
func classifyMediaImportance(candidate FetchCandidate, goals GoalSet) bool {
	return goals.Has(GoalVisual) || goals.Has(GoalInteractive)
}

// Fonts serve the visual goal.
func classifyFontImportance(candidate FetchCandidate, goals GoalSet) bool {
	return goals.Has(GoalVisual)
}

// Subtitles serve the textual goal.
func classifySubtitleImportance(candidate FetchCandidate, goals GoalSet) bool {
	return goals.Has(GoalTextual)
}

// Links serve the structural goal. Not reached in production: links become
// page tasks, which are never goal-filtered because following them is how the
// crawl reaches further pages.
func classifyLinkImportance(candidate FetchCandidate, goals GoalSet) bool {
	return goals.Has(GoalStructural)
}

// Frames serve visual and interactive goals. Unlike links they do not lead the
// crawl to further pages, so they can be filtered; a structural-only crawl
// archives no iframes.
func classifyFrameImportance(candidate FetchCandidate, goals GoalSet) bool {
	return goals.Has(GoalVisual) || goals.Has(GoalInteractive)
}

// Form action targets serve the interactive goal.
func classifyFormImportance(candidate FetchCandidate, goals GoalSet) bool {
	return goals.Has(GoalInteractive)
}

// Pages serve textual and structural goals. Not reached in production, since
// CandidatePage short-circuits earlier; the entry stays so a stray page is
// kept rather than dropped as an unregistered kind.
func classifyPageImportance(candidate FetchCandidate, goals GoalSet) bool {
	return goals.Has(GoalTextual) || goals.Has(GoalStructural)
}

// Resources of unknown kind are always fetched, which keeps the archive
// complete at the cost of some extra bytes.
func classifyOtherImportance(candidate FetchCandidate, goals GoalSet) bool {
	return true
}
