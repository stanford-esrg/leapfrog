package modules

import (
	"sort"
	"strings"
)

// BucketPage is a fetched seed page, ready to be parsed by CrawlSeed.
// FinalURL is where the seed's redirects ended (URL if there were none).
type BucketPage struct {
	URL      string
	FinalURL string
	HTML     string
	Policy   CrawlPolicy
}

// FrameworkBucket is the seed pages whose HTML showed the same set of
// frontend frameworks (see frameworkPossibilities).
type FrameworkBucket struct {
	Frameworks []string
	Pages      []BucketPage
}

// Bucketize groups the successfully fetched seed pages by detected framework
// set and returns the buckets in the order their pages are parsed: fewer
// frameworks first, then, within each framework count, an order that changes
// the set as little as possible from one bucket to the next. Pages within a
// bucket are sorted by URL.
func Bucketize(metadata []PageMetadata) []FrameworkBucket {
	bucketMap := make(map[string]*FrameworkBucket)

	for _, meta := range metadata {
		if meta.Error != nil {
			continue
		}

		pageURL := meta.FinalURL
		if pageURL == "" {
			pageURL = meta.URL
		}

		frameworks := normalizeFrameworks(meta.Frameworks)
		key := frameworkSetKey(frameworks)

		if _, ok := bucketMap[key]; !ok {
			bucketMap[key] = &FrameworkBucket{
				Frameworks: frameworks,
				Pages:      []BucketPage{},
			}
		}

		bucketMap[key].Pages = append(bucketMap[key].Pages, BucketPage{
			URL:      meta.URL,
			FinalURL: pageURL,
			HTML:     meta.HTML,
			Policy:   meta.Policy,
		})
	}

	var buckets []FrameworkBucket
	for _, bucket := range bucketMap {
		sort.Slice(bucket.Pages, func(i, j int) bool {
			left := bucket.Pages[i].FinalURL
			if left == "" {
				left = bucket.Pages[i].URL
			}

			right := bucket.Pages[j].FinalURL
			if right == "" {
				right = bucket.Pages[j].URL
			}

			return left < right
		})

		buckets = append(buckets, *bucket)
	}

	return orderBucketsByComplexityAndChurn(buckets)
}

// normalizeFrameworks trims, lowercases, dedupes and sorts framework names,
// so that equal sets get equal keys.
func normalizeFrameworks(frameworks []string) []string {
	seen := make(map[string]bool)

	var normalized []string

	for _, fw := range frameworks {
		fw = strings.TrimSpace(strings.ToLower(fw))
		if fw == "" {
			continue
		}

		if seen[fw] {
			continue
		}

		seen[fw] = true
		normalized = append(normalized, fw)
	}

	sort.Strings(normalized)

	return normalized
}

func frameworkSetKey(frameworks []string) string {
	if len(frameworks) == 0 {
		return "__none__"
	}

	return strings.Join(frameworks, "|")
}

// orderBucketsByComplexityAndChurn orders buckets by framework count,
// ascending, and greedily within each count. Each count's ordering starts
// from the framework set the previous count ended on.
func orderBucketsByComplexityAndChurn(buckets []FrameworkBucket) []FrameworkBucket {
	bySize := make(map[int][]FrameworkBucket)

	maxSize := 0
	for _, bucket := range buckets {
		size := len(bucket.Frameworks)
		bySize[size] = append(bySize[size], bucket)

		if size > maxSize {
			maxSize = size
		}
	}

	var ordered []FrameworkBucket
	var previous []string

	for size := 0; size <= maxSize; size++ {
		group := bySize[size]
		if len(group) == 0 {
			continue
		}

		orderedGroup := greedyOrderByFrameworkChurn(previous, group)
		ordered = append(ordered, orderedGroup...)

		previous = orderedGroup[len(orderedGroup)-1].Frameworks
	}

	return ordered
}

// greedyOrderByFrameworkChurn repeatedly takes the bucket cheapest to move to
// from the current framework set (see transitionCost), preferring the one with
// more pages on a tie. Greedy, so not necessarily the cheapest order overall.
func greedyOrderByFrameworkChurn(
	startFrameworks []string,
	buckets []FrameworkBucket,
) []FrameworkBucket {
	remaining := make([]FrameworkBucket, len(buckets))
	copy(remaining, buckets)

	var ordered []FrameworkBucket
	current := startFrameworks

	for len(remaining) > 0 {
		bestIndex := 0
		bestCost := transitionCost(current, remaining[0].Frameworks)

		for i := 1; i < len(remaining); i++ {
			cost := transitionCost(current, remaining[i].Frameworks)

			if cost < bestCost {
				bestCost = cost
				bestIndex = i
				continue
			}

			if cost == bestCost {
				if len(remaining[i].Pages) > len(remaining[bestIndex].Pages) {
					bestIndex = i
				}
			}
		}

		chosen := remaining[bestIndex]
		ordered = append(ordered, chosen)
		current = chosen.Frameworks

		remaining = append(remaining[:bestIndex], remaining[bestIndex+1:]...)
	}

	return ordered
}

// transitionCost counts the frameworks dropped and added between two sets.
// A dropped framework costs ten times an added one, so the ordering prefers
// buckets that keep the current frameworks.
func transitionCost(from []string, to []string) int {
	fromSet := sliceToSet(from)
	toSet := sliceToSet(to)

	dropped := 0
	added := 0

	for fw := range fromSet {
		if !toSet[fw] {
			dropped++
		}
	}

	for fw := range toSet {
		if !fromSet[fw] {
			added++
		}
	}

	return dropped*10 + added
}

func sliceToSet(items []string) map[string]bool {
	set := make(map[string]bool)

	for _, item := range items {
		set[item] = true
	}

	return set
}
