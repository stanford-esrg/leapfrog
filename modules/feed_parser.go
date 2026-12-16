package modules

import (
	"encoding/xml"
	"strings"
)

// IsFeedContentType reports whether contentType identifies an RSS or Atom
// feed. Generic application/xml and text/xml count too, since servers often
// mislabel feeds.
func IsFeedContentType(contentType string) bool {
	contentType = strings.ToLower(contentType)
	return strings.Contains(contentType, "rss+xml") ||
		strings.Contains(contentType, "atom+xml") ||
		strings.Contains(contentType, "application/xml") ||
		strings.Contains(contentType, "text/xml")
}

// isFeedAlternateLink reports whether a <link>'s rel and type mark it as a
// feed discovery link: rel="alternate" with an RSS, Atom or generic XML type.
func isFeedAlternateLink(rel string, typ string) bool {
	if !strings.Contains(rel, "alternate") {
		return false
	}
	typ = strings.ToLower(typ)
	return strings.Contains(typ, "rss+xml") ||
		strings.Contains(typ, "atom+xml") ||
		strings.Contains(typ, "application/xml") ||
		strings.Contains(typ, "text/xml")
}

// feedDocument parses both RSS 2.0 and Atom leniently; the branch for the
// other format stays empty. The struct tags name no namespace, so they match
// elements by local name in any namespace: extensions like media:thumbnail
// and content:encoded are picked up too.
type feedDocument struct {
	Channel struct {
		Items []feedItem `xml:"item"`
	} `xml:"channel"`
	Entries []feedEntry `xml:"entry"`
}

// feedItem is an RSS <item>.
type feedItem struct {
	Link         string      `xml:"link"`
	Description  string      `xml:"description"`
	Encoded      string      `xml:"encoded"` // content:encoded
	Enclosure    feedURLAttr `xml:"enclosure"`
	Thumbnail    feedURLAttr `xml:"thumbnail"` // media:thumbnail
	MediaContent feedURLAttr `xml:"content"`   // media:content (attrs only; a plain text <content> has no url attr and is harmlessly ignored)
}

// feedEntry is an Atom <entry>.
type feedEntry struct {
	Links   []feedLink `xml:"link"`
	Content string     `xml:"content"` // Atom inline content, may itself be HTML
	Summary string     `xml:"summary"`
}

type feedLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
}

type feedURLAttr struct {
	URL string `xml:"url,attr"`
}

// ExtractFeedCandidates parses body as an RSS/Atom feed and returns the
// article pages and media it references. Embedded HTML (<description>,
// content:encoded, <content>) is also run through ParseHTMLForCandidates,
// since summaries often contain <img> tags.
func ExtractFeedCandidates(feedURL string, body string) []FetchCandidate {
	var doc feedDocument
	if err := xml.Unmarshal([]byte(body), &doc); err != nil {
		return nil
	}

	var out []FetchCandidate

	for _, item := range doc.Channel.Items {
		out = appendFeedURL(out, feedURL, item.Link, CandidateLink, "feed:item/link")
		out = appendFeedURL(out, feedURL, item.Enclosure.URL, enclosureKind(item.Enclosure.URL), "feed:item/enclosure")
		out = appendFeedURL(out, feedURL, item.Thumbnail.URL, CandidateImage, "feed:media:thumbnail")
		out = appendFeedURL(out, feedURL, item.MediaContent.URL, CandidateImage, "feed:media:content")
		out = append(out, ParseHTMLForCandidates(feedURL, item.Description)...)
		out = append(out, ParseHTMLForCandidates(feedURL, item.Encoded)...)
	}

	for _, entry := range doc.Entries {
		for _, link := range entry.Links {
			if link.Rel == "" || link.Rel == "alternate" {
				out = appendFeedURL(out, feedURL, link.Href, CandidateLink, "feed:entry/link")
			}
		}
		out = append(out, ParseHTMLForCandidates(feedURL, entry.Content)...)
		out = append(out, ParseHTMLForCandidates(feedURL, entry.Summary)...)
	}

	return dedupeFetchCandidates(out)
}

// enclosureKind classifies an RSS enclosure, which may be audio, video or an
// image, by its extension, since the type attribute is unreliable.
func enclosureKind(url string) CandidateKind {
	lower := strings.ToLower(url)
	switch {
	case strings.HasSuffix(lower, ".jpg"), strings.HasSuffix(lower, ".jpeg"),
		strings.HasSuffix(lower, ".png"), strings.HasSuffix(lower, ".gif"),
		strings.HasSuffix(lower, ".webp"):
		return CandidateImage
	default:
		return CandidateMedia
	}
}

func appendFeedURL(out []FetchCandidate, baseURL string, raw string, kind CandidateKind, source string) []FetchCandidate {
	resolved, ok := resolveHTMLURL(baseURL, strings.TrimSpace(raw))
	if !ok {
		return out
	}
	// The feed is the initiator: it referenced this URL.
	return append(out, FetchCandidate{
		URL:          resolved,
		Kind:         kind,
		Source:       source,
		InitiatorURL: baseURL,
	})
}
