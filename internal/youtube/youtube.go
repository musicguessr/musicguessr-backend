package youtube

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"unicode"
)

//go:embed filters.json
var filtersJSON []byte

type filtersFile struct {
	UnwantedVariants []string `json:"unwanted_variants"`
	MixWordSuffixes  []string `json:"mix_word_suffixes"`
	OfficialMarkers  []string `json:"official_markers"`
}

// Cache allows plugging in a persistent store (see internal/rcache) so a
// video ID found for a given artist/title doesn't require a fresh yt-dlp
// subprocess + network search every time the same card is scanned again.
// Unset (nil) by default — SearchVideoID then behaves exactly as before.
type Cache interface {
	Get(key string) (videoID string, ok bool)
	Set(key, videoID string)
}

var (
	cacheMu sync.RWMutex
	cache   Cache
)

// SetCache installs a persistent cache for SearchVideoID results.
func SetCache(c Cache) {
	cacheMu.Lock()
	cache = c
	cacheMu.Unlock()
}

func getCache() Cache {
	cacheMu.RLock()
	defer cacheMu.RUnlock()
	return cache
}

// searchCacheKey must include allowVariants: a strict-mode miss and a
// variants-allowed hit for the same track are genuinely different results
// (original vs. remix/live/etc.) and must not be served interchangeably.
func searchCacheKey(artist, title string, allowVariants bool) string {
	v := "0"
	if allowVariants {
		v = "1"
	}
	return normalize(artist) + "|" + normalize(title) + "|" + v
}

// SearchVideoID finds the best YouTube video ID for a track via a yt-dlp
// search. If allowVariants is true and no original is found, a second pass
// is attempted that accepts remixes, acoustic versions, and other alt
// versions as a fallback.
func SearchVideoID(ctx context.Context, artist, title string, allowVariants bool) (string, error) {
	key := searchCacheKey(artist, title, allowVariants)
	if c := getCache(); c != nil {
		if videoID, ok := c.Get(key); ok {
			slog.Debug("youtube search cache hit", "artist", artist, "title", title)
			return videoID, nil
		}
	}

	// Use ASCII-normalized coreTitle for the query:
	// - removes diacritics so Polish/French/German chars don't confuse the search
	// - strips parenthetical version info ("(Radio edit)", "(feat. X)") for better recall
	// - removes commas and brackets that can break query parsing
	q := normalizeForQuery(artist) + " " + normalizeForQuery(coreTitle(title))
	slog.Info("youtube search start", "artist", artist, "title", title, "allowVariants", allowVariants)

	items, err := ytSearch(ctx, q, 8)
	if err != nil {
		return "", fmt.Errorf("yt-dlp search failed for %q – %q: %w", artist, title, err)
	}
	for i, item := range items {
		slog.Debug("yt-dlp search result", "index", i, "videoId", item.VideoID, "title", item.Title, "score", scoreMatch(item.Title, artist, title, false))
	}

	// Pass 1: strict — original only, no remixes/variants
	id, score := bestMatch(items, artist, title, false)
	if score >= 7 {
		slog.Info("youtube search success", "videoId", id, "score", score)
		if c := getCache(); c != nil {
			c.Set(key, id)
		}
		return id, nil
	}

	// Pass 2: relaxed — allow remixes/alt versions as fallback
	if allowVariants {
		id, score = bestMatch(items, artist, title, true)
		if score >= 7 {
			slog.Info("youtube matched variant fallback", "videoId", id, "score", score)
			if c := getCache(); c != nil {
				c.Set(key, id)
			}
			return id, nil
		}
	}

	// A failed lookup is deliberately not cached — the correct upload may
	// simply not exist on YouTube yet, or a scoring/query tweak later might
	// find it; permanently caching a negative result would make that
	// unrecoverable without a manual cache-bust.
	return "", fmt.Errorf("no confident match found for %q – %q", artist, title)
}

// bestMatch returns the video with the highest confidence score.
// relaxed=true skips variant disqualification (remix, acoustic, etc.) for fallback matching.
func bestMatch(items []ytSearchItem, artist, title string, relaxed bool) (string, int) {
	bestID := ""
	bestScore := 0
	for _, item := range items {
		if item.Type != "video" || item.VideoID == "" {
			continue
		}
		s := scoreMatch(item.Title, artist, title, relaxed)
		if s > bestScore {
			bestScore = s
			bestID = item.VideoID
		}
	}
	return bestID, bestScore
}

// filters are loaded from filters.json at init time via go:embed.
var (
	unwantedVariants []string
	mixWordSuffixes  []string
	officialMarkers  []string
)

func init() {
	var f filtersFile
	if err := json.Unmarshal(filtersJSON, &f); err != nil {
		panic("youtube: failed to parse filters.json: " + err.Error())
	}
	// Strip comment entries (start with "//") and empty strings.
	unwantedVariants = filterComments(f.UnwantedVariants)
	mixWordSuffixes = filterComments(f.MixWordSuffixes)
	officialMarkers = filterComments(f.OfficialMarkers)
	slog.Debug("youtube filters loaded",
		"unwanted", len(unwantedVariants),
		"mix_suffixes", len(mixWordSuffixes),
		"official", len(officialMarkers),
	)
}

// filterComments removes comment entries (starting with "//") and blank strings.
func filterComments(ss []string) []string {
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		s = strings.TrimSpace(s)
		if s == "" || strings.HasPrefix(s, "//") {
			continue
		}
		out = append(out, s)
	}
	return out
}

// coreTitle strips trailing version/feature suffixes from a track title so that
// word-coverage scoring only requires the core song name, not variant metadata.
//
// Examples:
//
//	"Maczo (Dub)"              → "Maczo"
//	"Wake Me Up (feat. ...)"   → "Wake Me Up"
//	"Loca Bambina - Radio edit"→ "Loca Bambina"
//	"99 Luftballons"           → "99 Luftballons"   (unchanged)
func coreTitle(s string) string {
	// Strip "(X)" / "[X]" suffix first — most common in Spotify titles
	if idx := strings.Index(s, " ("); idx > 0 {
		return s[:idx]
	}
	if idx := strings.Index(s, " ["); idx > 0 {
		return s[:idx]
	}
	// Strip " - X" suffix — used when Spotify encodes version info without parens
	// e.g. "Loca Bambina - Radio edit", "Song Title - Remastered"
	// Spotify track titles rarely contain " - " as part of the real name,
	// so this is a safe heuristic.
	if idx := strings.Index(s, " - "); idx > 0 {
		return s[:idx]
	}
	return s
}

func scoreMatch(videoTitle, artist, title string, relaxed bool) int {
	normVid := normalizeForMatch(videoTitle)
	normTitle := normalizeForMatch(title)
	normArtist := normalizeForMatch(artist)
	normCore := normalizeForMatch(coreTitle(title))
	// Shortness is judged before the extended folding can lengthen a word
	// ("Þú" -> "thu" must still count as a one-/two-letter title).
	coreIsShort := len(meaningfulWords(normalizeMatch(coreTitle(title), false))) == 0

	if !relaxed {
		// Disqualify non-original versions unless the original title/artist itself contains the marker
		// (e.g. "Live and Let Die" legitimately contains "live"; "Cover Me" contains "cover")
		for _, v := range unwantedVariants {
			if strings.Contains(normVid, v) &&
				!strings.Contains(normTitle, v) &&
				!strings.Contains(normArtist, v) {
				slog.Debug("youtube disqualified non-original", "video", videoTitle, "marker", v)
				return 0
			}
		}

		// Disqualify video titles that contain a word ending with a mix suffix
		// (catches "NoMexMix", "DubMix", "LoungeMix", etc.) unless the original has it too.
		for _, w := range strings.Fields(normVid) {
			for _, sfx := range mixWordSuffixes {
				if strings.HasSuffix(w, sfx) &&
					!strings.Contains(normTitle, w) &&
					!strings.Contains(normArtist, w) {
					slog.Debug("youtube disqualified mix-variant", "video", videoTitle, "word", w)
					return 0
				}
			}
		}
	}

	vidWords := wordSet(normVid)
	// Use core title (without parentheticals) for required word coverage.
	// Parenthetical content like "(Dub)" or "(feat. X)" is version metadata — the video may
	// legitimately omit it while still being the correct original upload.
	titleWords := meaningfulWords(normCore)
	artistWords := meaningfulWords(normArtist)

	// A title made only of 1–2 letter words ("9 to 5", "A Te", "Ji Ji Ji",
	// "24.11.94") has nothing left after meaningfulWords and could never
	// match. Such tiny words match almost any video as an unordered set, so
	// here the whole title must appear as a contiguous run of words in the
	// video title ("5 to 9" is not "9 to 5", "Ji" is not "Ji Ji Ji") and the
	// whole artist name (any one of a comma-separated list) must appear too.
	shortTitle := false
	if coreIsShort || len(titleWords) == 0 {
		if normCore == "" {
			return 0
		}
		if !containsPhrase(normVid, normCore) || !anyArtistPhrase(normVid, artist) {
			return 0
		}
		shortTitle = true
		titleWords = strings.Fields(normCore)
	}

	matched := 0
	for _, w := range titleWords {
		if vidWords[w] {
			matched++
		}
	}

	ratio := float64(matched) / float64(len(titleWords))
	if ratio < 0.7 {
		return 0
	}
	score := int(ratio * 10) // 7–10

	// Bonus for artist match
	for _, w := range artistWords {
		if vidWords[w] {
			score += 2
			break
		}
	}
	if shortTitle {
		// The whole artist name was already required above.
		score += 2
	}

	// Bonus for official upload markers — each matching marker adds +1 (max +3 total).
	// e.g. "Official Music Video" → +2, "Oficjalny Teledysk" → +2, "Official Audio" → +2
	officialBonus := 0
	for _, m := range officialMarkers {
		if strings.Contains(normVid, m) {
			officialBonus++
		}
	}
	if officialBonus > 3 {
		officialBonus = 3
	}
	score += officialBonus

	return score
}

// containsPhrase reports whether phrase occurs in s as a contiguous run of
// whole words. Both are expected to be normalized already.
func containsPhrase(s, phrase string) bool {
	return phrase != "" && strings.Contains(" "+s+" ", " "+phrase+" ")
}

// anyArtistPhrase reports whether the video title contains the full name of
// at least one of the track's artists (Spotify joins several with commas).
func anyArtistPhrase(normVid, artist string) bool {
	for _, a := range strings.Split(artist, ",") {
		if containsPhrase(normVid, normalizeForMatch(a)) {
			return true
		}
	}
	return false
}

func wordSet(s string) map[string]bool {
	set := make(map[string]bool)
	for _, w := range strings.Fields(s) {
		set[w] = true
	}
	return set
}

// meaningfulWords returns words longer than 2 characters (skip "w", "to", "in", "a", etc.)
func meaningfulWords(s string) []string {
	var out []string
	for _, w := range strings.Fields(s) {
		if len([]rune(w)) > 2 {
			out = append(out, w)
		}
	}
	return out
}

var diacritics = strings.NewReplacer(
	"ą", "a", "ć", "c", "ę", "e", "ł", "l", "ń", "n", "ó", "o", "ś", "s", "ź", "z", "ż", "z",
	"à", "a", "á", "a", "â", "a", "ä", "a", "ã", "a",
	"è", "e", "é", "e", "ê", "e", "ë", "e",
	"ì", "i", "í", "i", "î", "i", "ï", "i",
	"ò", "o", "ô", "o", "ö", "o", "õ", "o",
	"ù", "u", "ú", "u", "û", "u", "ü", "u",
	"ñ", "n", "ç", "c", "ß", "ss",
)

// matchDiacritics folds letters the base table above doesn't know (Romanian,
// Nordic, Czech/Slovak, Baltic, Turkish, Icelandic, macrons). Used only by
// normalizeForMatch: normalize() builds the persistent cache key and
// normalizeForQuery the search query, and both must stay exactly as they were.
// Seen in production: Spotify "Bună seara, iubite!" never matched the video
// "Buna seara, iubite" because "ă" was not folded.
var matchDiacritics = strings.NewReplacer(
	"ă", "a", "ș", "s", "ş", "s", "ț", "t", "ţ", "t",
	"å", "a", "æ", "ae", "ø", "o", "œ", "oe",
	"š", "s", "č", "c", "ř", "r", "ž", "z", "ě", "e", "ů", "u", "ý", "y", "ÿ", "y",
	"ď", "d", "ť", "t", "ň", "n", "ľ", "l", "ĺ", "l", "ŕ", "r", "đ", "d",
	"ő", "o", "ű", "u", "ğ", "g", "ı", "i", "ð", "d", "þ", "th",
	"ā", "a", "ē", "e", "ī", "i", "ō", "o", "ū", "u", "ė", "e", "į", "i", "ų", "u",
	"ģ", "g", "ķ", "k", "ļ", "l", "ņ", "n",
)

var punct = strings.NewReplacer(
	"-", " ", "_", " ", ".", " ", ",", " ", ":", " ", ";", " ",
	"(", " ", ")", " ", "[", " ", "]", " ", "{", " ", "}", " ",
	"'", "", "'", "", "\"", "", "!", "", "?", "", "&", " ",
	"/", " ", "\\", " ", "|", " ", "+", " ", "=", " ",
)

func normalize(s string) string {
	s = strings.ToLower(s)
	s = diacritics.Replace(s)
	s = punct.Replace(s)
	return strings.Join(strings.Fields(s), " ")
}

var (
	// Curly and look-alike apostrophes Spotify and YouTube titles mix freely:
	// "Je T’aime" (Spotify) vs "Je t'aime" (video) used to never match.
	apostrophes = strings.NewReplacer("’", "'", "ʼ", "'", "‘", "'", "`", "'", "´", "'")
	// "D.A.N.C.E." — single letters separated by dots. normalize() turns each
	// dot into a space, leaving one-letter "words" that meaningfulWords drops,
	// so the title had nothing left to match at all.
	dottedAcronym = regexp.MustCompile(`\b[a-z](?:\.[a-z])+\b\.?`)
	// French/Italian/Dutch elision before a vowel ("m'en", "l'amour", "t'aime").
	// Videos write these inconsistently ("Moi, je m'en fous" vs "Moi j'm'en
	// fous"), so the elided letter is dropped on both sides. Limited to d l j m
	// n s t c before a vowel or h so English contractions ("I'm", "don't",
	// "c'mon") keep matching exactly as before.
	elision = regexp.MustCompile(`\b[dljmnstc]'([aeiouyh])`)
)

// normalizeForMatch is normalize() plus the title-variation folding above. It
// is only for comparing a video title against a track: normalize() itself also
// builds the persistent cache key (searchCacheKey), which must not change or
// every cached lookup whose title has an apostrophe or a dotted acronym would
// be orphaned.
func normalizeForMatch(s string) string { return normalizeMatch(s, true) }

// normalizeMatch is normalizeForMatch with the extended folding optional.
// Folding "þ" to "th" or "æ" to "ae" lengthens words, so anything that asks
// "is this word short?" must look at the unextended form (extended=false).
func normalizeMatch(s string, extended bool) string {
	s = strings.ToLower(s)
	s = diacritics.Replace(s)
	if extended {
		// Drop combining marks first so decomposed spellings ("a" + U+0306)
		// fold like their precomposed forms; the stdlib has no NFC.
		s = strings.Map(func(r rune) rune {
			if unicode.Is(unicode.Mn, r) {
				return -1
			}
			return r
		}, s)
		s = matchDiacritics.Replace(s)
	}
	s = apostrophes.Replace(s)
	s = dottedAcronym.ReplaceAllStringFunc(s, func(m string) string { return strings.ReplaceAll(m, ".", "") })
	s = elision.ReplaceAllString(s, "$1")
	return normalize(s)
}

// normalizeForQuery prepares a string for use as an Invidious/YouTube search query.
// It removes diacritics and search-breaking punctuation (commas, brackets, etc.)
// but preserves word spacing so the query remains readable by the search engine.
func normalizeForQuery(s string) string {
	s = strings.ToLower(s)
	s = diacritics.Replace(s)
	s = punct.Replace(s)
	return strings.Join(strings.Fields(s), " ")
}
