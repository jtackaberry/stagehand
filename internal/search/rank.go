package search

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/tv"
)

// Resolution is a release's resolution class, as its name declares it.
type Resolution int

const (
	// ResSD covers 480p, 576p and anything that doesn't say.
	ResSD Resolution = iota
	Res720
	Res1080
	Res2160
)

var resolutionNames = [...]string{"sd", "720p", "1080p", "2160p"}

func (r Resolution) String() string { return resolutionNames[r] }

// Label is the resolution as people read it: "SD" rather than "sd".
func (r Resolution) Label() string {
	if r == ResSD {
		return "SD"
	}
	return r.String()
}

// MarshalText writes the name, so score details stay readable when stored.
func (r Resolution) MarshalText() ([]byte, error) { return []byte(r.String()), nil }

// UnmarshalText reads what MarshalText writes.
func (r *Resolution) UnmarshalText(b []byte) error {
	i := slices.Index(resolutionNames[:], string(b))
	if i < 0 {
		return fmt.Errorf("search: %q is not a resolution", b)
	}
	*r = Resolution(i)
	return nil
}

// defaultModifiers are release tags worth preferring. Keys are matched as token sequences, so
// "web-dl" matches WEB-DL, WEB.DL and WEB DL alike.
var defaultModifiers = map[string]int{
	"bluray":  10,
	"blu-ray": 10,
	"bdrip":   10,
	"proper":  9,
	"repack":  7,
	"re-pack": 7,
	"web-dl":  3,
	"webdl":   3,
	"web":     3,
	"webrip":  2,
	"web-rip": 2,
}

// classOf is the class of resolution a subscription accepts that a release's belongs to.
func classOf(r Resolution) tv.Resolution {
	switch r {
	case Res2160:
		return tv.ResolutionUHD
	case Res720, Res1080:
		return tv.ResolutionHD
	}
	return tv.ResolutionSD
}

// refused reports whether a series won't take a resolution at all: one outside its
// resolutions. A series that doesn't say takes them all.
func refused(rs tv.Resolutions, r Resolution) bool {
	return len(rs) > 0 && !slices.Contains(rs, classOf(r))
}

// resolutionsOf expands a series' resolutions into the release resolutions they accept, most
// preferred first: HD is 1080p then 720p. A series that doesn't say takes them all, best first.
func resolutionsOf(rs tv.Resolutions) []Resolution {
	if len(rs) == 0 {
		rs = tv.AllResolutions
	}
	var out []Resolution
	for _, r := range rs {
		switch r {
		case tv.ResolutionUHD:
			out = append(out, Res2160)
		case tv.ResolutionHD:
			out = append(out, Res1080, Res720)
		case tv.ResolutionSD:
			out = append(out, ResSD)
		}
	}
	return out
}

// placeScore is a place in a list of preferences as the score has it: 3 for the first, then 2,
// 1 and 0. A list has at most four places, so none is ever below zero.
func placeScore(i int) int { return max(3-i, 0) }

// ScoreLayout identifies how Pack lays out a score's fields. Stored scores packed under an
// older layout can't be compared with new ones, so the store remembers the layout its scores
// were packed in, and a change re-ranks them (see Rerank). Bump it with any change to Pack, or
// to what a field means.
//
// Layout 2 added DynamicRange and made Resolution the place in the series' resolutions.
const ScoreLayout = 2

type modifier struct {
	name  string
	toks  []string
	score int
}

// Scoring holds the ranking tables with the user's configuration merged in.
type Scoring struct {
	sizes     [4]config.SizeBand
	modifiers []modifier
}

// NewScoring merges the user's scoring config over the built-in tables. Config loading has
// already validated it, so an error here means a config that skipped loading.
func NewScoring(cfg config.Scoring) (*Scoring, error) {
	bands, err := cfg.Bands()
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}
	sc := &Scoring{}
	for r := ResSD; r <= Res2160; r++ {
		sc.sizes[r] = bands[r.String()]
	}

	merged := maps.Clone(defaultModifiers)
	for k, v := range cfg.Modifiers {
		merged[strings.ToLower(k)] = v
	}
	for name, score := range merged {
		if score < 0 || score > 255 {
			clamped := min(max(score, 0), 255)
			log.Warn("scoring modifier out of range, clamped", "modifier", name, "score", score, "clamped", clamped)
			score = clamped
		}
		if score == 0 {
			continue
		}
		var toks []string
		for _, t := range tokenize(name) {
			toks = append(toks, t.text)
		}
		if len(toks) == 0 {
			log.Warn("scoring modifier has no letters or digits, ignored", "modifier", name)
			continue
		}
		sc.modifiers = append(sc.modifiers, modifier{name: name, toks: toks, score: score})
	}
	// Sorted so ties between equal scores resolve the same way every run.
	slices.SortFunc(sc.modifiers, func(a, b modifier) int {
		if a.score != b.score {
			return b.score - a.score
		}
		return strings.Compare(a.name, b.name)
	})
	return sc, nil
}

// MinSize is the smallest file worth asking a searcher for, in bytes: the lowest size floor
// among the resolutions the series accepts.
func (sc *Scoring) MinSize(rs tv.Resolutions, runtime int) int64 {
	floor := math.Inf(1)
	for r := ResSD; r <= Res2160; r++ {
		if !refused(rs, r) {
			floor = min(floor, sc.sizes[r].Min)
		}
	}
	return int64(floor * float64(runtimeOr(runtime)) * mib)
}

const mib = 1 << 20

// runtimeOr gives unknown runtimes the length of a half-hour show, the commonest case.
func runtimeOr(minutes int) int {
	if minutes <= 0 {
		return 30
	}
	return minutes
}

// Score is a candidate's ranking, field by field. The fields are compared in declaration
// order, which Pack encodes; the rest of the struct explains how each value was arrived at.
type Score struct {
	// Strict is a match by the title rule, which beats any possible match, whatever else
	// either has: a possible match is only ever downloaded once the user chooses it, so it
	// mustn't stand in front of one that can be had. ExtraWords are a possible match's words
	// between the title and the code, which are why it's only possible.
	Strict     bool   `json:"strict"`
	ExtraWords string `json:"extra_words,omitempty"`
	// SingleEpisode beats a file holding several, which would have to be stored twice.
	SingleEpisode bool `json:"single_episode"`
	// FilenameMatch beats a match by post subject, since the filename is what we'll get.
	FilenameMatch bool `json:"filename_match"`
	// Extension is mkv 3, mp4 2, avi 1, other 0. A container we'd have to remux is a real cost,
	// so it outranks quality.
	Extension int    `json:"extension"`
	Ext       string `json:"ext"`
	// InBand is set when the size is sensible for the file's resolution. It outranks
	// resolution so that a 40 GB 1080p file loses to a reasonable 720p one.
	InBand bool `json:"in_band"`
	// Resolution is the resolution's place in the series' resolutions, expanded (see
	// resolutionsOf): 3 for the first. It outranks dynamic range, so a 2160p SDR file beats a
	// 1080p HDR one.
	Resolution     int            `json:"resolution"`
	ResolutionName Resolution     `json:"resolution_name"`
	Resolutions    tv.Resolutions `json:"resolutions,omitempty"`
	// DynamicRange is the best place, among the series' dynamic ranges, of one the file
	// satisfies: 3 for the first. DynamicRangeTags are the tags it was read from, Satisfies
	// what they make the file play as, and DynamicRangeMatch the accepted value that placed it.
	DynamicRange      int               `json:"dynamic_range"`
	DynamicRangeTags  []DynamicRangeTag `json:"dynamic_range_tags,omitempty"`
	Satisfies         tv.DynamicRanges  `json:"satisfies,omitempty"`
	DynamicRangeMatch tv.DynamicRange   `json:"dynamic_range_match,omitempty"`
	DynamicRanges     tv.DynamicRanges  `json:"dynamic_ranges,omitempty"`
	// Language is how early the release's audio comes in the subscription's audio
	// preference: 3 for the first language, 2 for the second, 1 for any later one, 0 for
	// none; see languageOf. It outranks codec tags because a DTS track in a language you
	// don't want isn't better audio.
	Language    int    `json:"language"`
	LanguageTag string `json:"language_tag,omitempty"`
	// AV scores the codec tags; see avScore.
	AV    int    `json:"av"`
	Video string `json:"video,omitempty"`
	Audio string `json:"audio,omitempty"`
	// Modifier is the best release tag's score. It outranks size so that a PROPER or Blu-ray
	// release isn't beaten by one that's merely somewhat bigger.
	Modifier     int    `json:"modifier"`
	ModifierName string `json:"modifier_name,omitempty"`
	// Size is how close the size is to ideal, 63 best; see sizeBucket.
	Size     int     `json:"size"`
	MBPerMin float64 `json:"mb_per_min"`
	// Equivalent is MBPerMin as H.264 would need it, which is what the bands are in; see
	// codecFactor.
	Equivalent float64 `json:"equivalent"`
	Ideal      float64 `json:"ideal"`
	// Recency is days since 2000-01-01, the last tie-break: a newer post of the same thing is
	// more likely to be complete.
	Recency int `json:"recency"`

	// Disqualified says why the candidate must never be selected, empty if it may be.
	Disqualified string `json:"disqualified,omitempty"`
	// Refused says why the series doesn't accept the release, which the user may overrule by
	// choosing it, where they can't a disqualification. RefusedResolution and
	// RefusedDynamicRange say which of the two it was. A disqualified release isn't refused.
	Refused             string `json:"refused,omitempty"`
	RefusedResolution   bool   `json:"refused_resolution,omitempty"`
	RefusedDynamicRange bool   `json:"refused_dynamic_range,omitempty"`

	// TagsFrom is the index of the first filename token tags were read from, which is what a
	// re-rank needs to read them again the same way. Layout is the ScoreLayout this was packed
	// in.
	TagsFrom int `json:"tags_from"`
	Layout   int `json:"layout"`
}

func bit(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// Pack folds the score into one integer that orders candidates the way the fields do, for the
// store to persist and sort by. Each field is clamped to its width, so one can never spill into
// the next.
func (s Score) Pack() int64 {
	field := func(v, width int) int64 { return int64(min(max(v, 0), 1<<width-1)) }
	return bit(s.Strict)<<45 |
		bit(s.SingleEpisode)<<44 |
		bit(s.FilenameMatch)<<43 |
		field(s.Extension, 2)<<41 |
		bit(s.InBand)<<40 |
		field(s.Resolution, 2)<<38 |
		field(s.DynamicRange, 2)<<36 |
		field(s.Language, 2)<<34 |
		field(s.AV, 4)<<30 |
		field(s.Modifier, 8)<<22 |
		field(s.Size, 6)<<16 |
		field(s.Recency, 16)
}

// Matched is a candidate with what MatchCandidate learned about it.
type Matched struct {
	Candidate tv.Candidate
	Match     Match
}

// Scored is a candidate for one episode, ranked.
type Scored struct {
	tv.Candidate
	// Detail is the score unpacked. ScoreDetail carries the same as JSON, so it isn't repeated.
	Detail Score `json:"-"`
}

// Rank scores each candidate and returns them per episode, best first.
//
// Each candidate's score depends on nothing but the candidate itself, so the order is total
// and can't depend on the order candidates arrived in. A pairwise comparator can't promise
// that: with rules like "within 20% counts as equal", three files can each beat the next.
func Rank(cands []Matched, req Request, sc *Scoring) map[int64][]Scored {
	out := make(map[int64][]Scored)
	for _, m := range cands {
		s := sc.Score(m.Candidate, m.Match, req.Series)
		detail, _ := json.Marshal(s)
		for _, id := range m.Match.Episodes {
			c := m.Candidate
			c.EpisodeID = id
			c.Score = s.Pack()
			c.ScoreDetail = detail
			c.Disqualified = s.Disqualified != ""
			c.Refused = s.Refused
			c.Possible = m.Match.Possible
			c.ExtraWords = len(m.Match.Extra)
			out[id] = append(out[id], Scored{Candidate: c, Detail: s})
		}
	}
	for _, list := range out {
		slices.SortStableFunc(list, func(a, b Scored) int {
			switch {
			case a.Score != b.Score:
				return cmp.Compare(b.Score, a.Score)
			case a.Size != b.Size:
				return cmp.Compare(b.Size, a.Size)
			}
			return strings.Compare(a.DedupKey, b.DedupKey)
		})
	}
	return out
}

var (
	// WebM is Matroska with a narrower set of codecs, so it verifies as well as mp4 does.
	extensions = map[string]int{"mkv": 3, "mp4": 2, "webm": 2, "avi": 1}
	// Containers we won't take, archives and split files (".r01", ".mkv.001"), and the
	// non-video files that travel with posts.
	disqualified = regexp.MustCompile(`^(wmv|mpe?g|ts|rar|r\d\d|\d{3}|zip|7z|iso|exe|par2|nfo|sfv)$`)
)

// epoch is where Recency counts from. Sixteen bits of days from here lasts until 2179.
var epoch = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// Score rates a candidate, given how it matched.
func (sc *Scoring) Score(c tv.Candidate, m Match, series SeriesRef) Score {
	s := Score{
		Strict:        !m.Possible,
		ExtraWords:    strings.Join(m.Extra, " "),
		Resolutions:   series.Resolutions,
		DynamicRanges: series.DynamicRange,
		SingleEpisode: m.Span == 1,
		FilenameMatch: m.ByFilename,
		Layout:        ScoreLayout,
	}
	toks := tokenize(c.Filename)
	s.TagsFrom = min(m.TagsFrom, len(toks))
	toks = toks[s.TagsFrom:]

	s.Ext = strings.ToLower(strings.TrimPrefix(filepath.Ext(c.Filename), "."))
	s.Extension = extensions[s.Ext]
	if disqualified.MatchString(s.Ext) {
		s.Disqualified = fmt.Sprintf("extension %s", s.Ext)
	}

	res := resolutionOf(toks)
	s.ResolutionName = res
	var refusals []string
	if i := slices.Index(resolutionsOf(s.Resolutions), res); i >= 0 {
		s.Resolution = placeScore(i)
	} else {
		s.RefusedResolution = true
		refusals = append(refusals, fmt.Sprintf("%s isn't among this series' resolutions", res.Label()))
	}

	s.DynamicRangeTags, s.Satisfies = dynamicRangeOf(toks, c.Filename)
	accepted := s.DynamicRanges
	if len(accepted) == 0 {
		accepted = tv.AllDynamicRanges
	}
	if i := slices.IndexFunc(accepted, func(d tv.DynamicRange) bool { return slices.Contains(s.Satisfies, d) }); i >= 0 {
		s.DynamicRange, s.DynamicRangeMatch = placeScore(i), accepted[i]
	} else {
		s.RefusedDynamicRange = true
		if len(s.DynamicRangeTags) > 1 {
			refusals = append(refusals, fmt.Sprintf("%s aren't among this series' dynamic ranges", formatsAnd(s.DynamicRangeTags)))
		} else {
			refusals = append(refusals, fmt.Sprintf("%s isn't among this series' dynamic ranges", formatsAnd(s.DynamicRangeTags)))
		}
	}

	s.LanguageTag, s.Language = languageOf(toks, series.Audio, series.Original)
	s.Video, s.Audio, s.AV = avScore(toks)
	s.ModifierName, s.Modifier = sc.modifierOf(toks)

	band := sc.sizes[res]
	s.Ideal = band.Ideal
	if c.Size <= 0 {
		if s.Disqualified == "" {
			s.Disqualified = "size unknown"
		}
	} else {
		s.MBPerMin = float64(c.Size) / mib / float64(runtimeOr(series.Runtime))
		s.Equivalent = s.MBPerMin * codecFactor(s.Video)
		s.InBand, s.Size = sizeBucket(s.Equivalent, band)
		if s.Equivalent < band.Min && s.Disqualified == "" {
			s.Disqualified = fmt.Sprintf("%.1f MB/min (%.1f as H.264) is below the %s minimum of %g",
				s.MBPerMin, s.Equivalent, res, band.Min)
		}
	}
	// Samples are posted alongside releases and look like a tiny copy of them. Read from the
	// whole name, since some put the word first ("sample-show.s01e02").
	if s.Disqualified == "" && slices.ContainsFunc(tokenize(c.Filename), func(t token) bool { return t.text == "sample" }) {
		s.Disqualified = "a sample"
	}

	if !c.PostedAt.IsZero() {
		s.Recency = min(max(int(c.PostedAt.Sub(epoch).Hours()/24), 0), math.MaxUint16)
	}
	// A hard reason wins: a release that can't be had at all isn't one the user may overrule.
	if s.Disqualified == "" && len(refusals) > 0 {
		s.Refused = strings.Join(refusals, ", and ")
	} else {
		s.RefusedResolution, s.RefusedDynamicRange = false, false
	}
	return s
}

// codecFactor converts a codec's MB per minute to what H.264 would need for the same quality,
// so one set of size bands serves both. Live results put HEVC 1080p releases at a median of
// 19 MB/min against H.264's 48, and AV1 lower still. Two is deliberately conservative for
// AV1. Untagged files are assumed to be H.264, the commonest case.
func codecFactor(video string) float64 {
	switch video {
	case "hevc", "av1":
		return 2
	}
	return 1
}

// sizeBucket places a size relative to its resolution's band, in steps of 20%.
//
// In band, the score falls with distance from ideal, faster below it than above: given two
// files equally far from ideal, the bigger one is probably the better encode. Out of band, it
// falls with distance from the edge, so the least extreme oversized file wins among those.
//
// Bucketing means two sizes either side of a boundary compare as different even when they're
// nearly equal, where a "within 20% is equal" pairwise test would call them the same. That's
// deliberate: the pairwise test isn't transitive, and a sort built on it orders by accident.
// Don't turn this into a pairwise comparison.
func sizeBucket(mb float64, b config.SizeBand) (inBand bool, bucket int) {
	var d float64
	switch {
	case mb > b.Max:
		d = math.Log(mb / b.Max)
	case mb < b.Min:
		d = math.Log(b.Min / mb)
	default:
		inBand = true
		d = math.Log(mb / b.Ideal)
		if d < 0 {
			d *= -1.5
		}
	}
	return inBand, min(max(63-int(math.Round(d/math.Log(1.2))), 0), 63)
}

// resolutionOf reads the resolution tag. An explicit line count beats "4K" or "UHD", which also
// turn up describing the source: "1080p.UHD.BluRay" is a 1080p encode of a UHD disc.
func resolutionOf(toks []token) Resolution {
	explicit, loose := ResSD, ResSD
	for _, t := range toks {
		switch t.text {
		case "2160p":
			explicit = max(explicit, Res2160)
		case "1080p", "1080i":
			explicit = max(explicit, Res1080)
		case "720p":
			explicit = max(explicit, Res720)
		case "4k", "uhd":
			loose = Res2160
		}
	}
	if explicit != ResSD {
		return explicit
	}
	return loose
}

var (
	reVideo      = regexp.MustCompile(`^(?:[xh]26[45]|avc|hevc|av1)$`)
	reVideoSplit = regexp.MustCompile(`^26[45]$`) // the 264 of "H.264"
	// Channel counts stick to the codec when tokenized: "DTS5.1" is "dts5", "1".
	reBetterAudio = regexp.MustCompile(`^(?:e?ac3|ddpa?\d?|dd\d?|dts(?:hd)?\d?|truehd\d?|atmos|flac\d?)$`)
	reAAC         = regexp.MustCompile(`^aac\d?$`)
)

// avScore rates the codec tags.
//
//	video  better audio  6     no video  better audio  4
//	video  untagged      5     no video  untagged      3
//	video  AAC only      2     no video  AAC only      1
//
// A release naming AAC and nothing better probably has nothing better, whereas an untagged one
// may well carry AC3 or DTS, so AAC alone ranks below saying nothing at all. AAC alongside a
// better tag is usually a secondary track and doesn't count against the file.
func avScore(toks []token) (video, audio string, score int) {
	aac := false
	for i, t := range toks {
		switch {
		case reVideo.MatchString(t.text):
			video = videoName(t.text)
		case (t.text == "h" || t.text == "x") && i+1 < len(toks) && reVideoSplit.MatchString(toks[i+1].text):
			video = videoName(t.text + toks[i+1].text)
		case reBetterAudio.MatchString(t.text):
			audio = t.text
		case t.text == "ac" && i+1 < len(toks) && toks[i+1].text == "3":
			// "AC-3", and the tail of "E-AC-3".
			audio = "ac3"
		case reAAC.MatchString(t.text):
			aac = true
		}
	}
	switch {
	case audio != "":
		score = 4
	case aac:
		audio, score = "aac", 1
	default:
		score = 3
	}
	if video != "" {
		if audio == "aac" {
			score = 2
		} else {
			score += 2
		}
	}
	return video, audio, score
}

// languageTags name audio languages. On their own they say what the release's audio is.
var languageTags = map[string][]string{
	"english": {"eng"}, "eng": {"eng"},
	"french": {"fra"}, "truefrench": {"fra"}, "vff": {"fra"},
	"german": {"deu"}, "castellano": {"spa"}, "spanish": {"spa"}, "latino": {"spa"},
	"ita": {"ita"}, "italian": {"ita"}, "dutch": {"nld"}, "flemish": {"nld"},
	"swedish": {"swe"}, "danish": {"dan"}, "norwegian": {"nor"}, "finnish": {"fin"},
	// Nordic releases carry several Scandinavian tracks.
	"nordic": {"swe", "dan", "nor", "fin"},
	"polish": {"pol"}, "russian": {"rus"}, "czech": {"ces"}, "hungarian": {"hun"},
	"turkish": {"tur"}, "portuguese": {"por"}, "hindi": {"hin"},
	"japanese": {"jpn"}, "jap": {"jpn"}, "jpn": {"jpn"}, "korean": {"kor"},
	"chinese": {"zho"}, "mandarin": {"zho"}, "cantonese": {"zho"},
}

var (
	// dualTags say the original audio is there alongside whatever else is named.
	dualTags = []string{"multi", "dual"}
	// subTags say the release is subtitled, so the audio is the original. A language
	// directly before one ("Eng.Sub"), or anywhere after one ("SUB.ITA", "[Multiple
	// Subtitle][ENG][POR-BR]..."), names the subtitles, not the audio.
	subTags = []string{"sub", "subs", "subbed", "subtitle", "subtitles", "subtitled", "multisub", "multisubs",
		"hardsub", "hardsubs", "softsub", "softsubs", "subfrench", "vostfr", "nlsubs", "swesub", "hebsub"}
	// dubTags say the audio is a dub, without necessarily saying which language.
	dubTags = []string{"dub", "dubbed"}
)

// languageOf rates a release by how early its audio language comes in the preference audio,
// returning the tags it went by and a score: 3 for the first preference, 2 for the second, 1
// for any later one, 0 for none.
//
// The audio is read from the tags. A language name says that's the audio, MULTI, DUAL and
// "German.DL" add the original, subtitle tags mean the original, and no tags at all mean the
// original too, since that's what an untagged release almost always is. When the original
// language isn't known, a release taken to be in it scores 2: no reason to prefer or avoid it.
func languageOf(toks []token, audio []string, original string) (string, int) {
	const originalAudio = ""
	var langs, tags []string
	add := func(tag string, codes ...string) {
		tags = append(tags, tag)
		for _, c := range codes {
			if !slices.Contains(langs, c) {
				langs = append(langs, c)
			}
		}
	}
	dubbed, subtitled := false, false
	for i, t := range toks {
		next := ""
		if i+1 < len(toks) {
			next = toks[i+1].text
		}
		codes, named := languageTags[t.text]
		// "DL" is dual-language only after a language ("German.DL"). Elsewhere it's the tail
		// of WEB-DL.
		dualDL := t.text == "dl" && i > 0 && languageTags[toks[i-1].text] != nil
		switch {
		case named && (subtitled || slices.Contains(subTags, next)):
			// Subtitles in that language, so not the audio.
		case named:
			add(t.text, codes...)
		case slices.Contains(subTags, t.text):
			add(t.text, originalAudio)
			subtitled = true
		case dualDL, slices.Contains(dualTags, t.text):
			add(t.text, originalAudio)
		case slices.Contains(dubTags, t.text):
			tags, dubbed = append(tags, t.text), true
		}
	}
	// A dub of no stated language is no language we can match.
	if len(langs) == 0 && !dubbed {
		langs = []string{originalAudio}
	}
	best := 0
	for _, l := range langs {
		if l == originalAudio {
			if original == "" {
				best = max(best, 2)
				continue
			}
			l = original
		}
		if i := slices.Index(audio, l); i >= 0 {
			best = max(best, 3-min(i, 2))
		}
	}
	return strings.Join(tags, "+"), best
}

func videoName(tag string) string {
	switch {
	case strings.HasSuffix(tag, "264") || tag == "avc":
		return "h264"
	case strings.HasSuffix(tag, "265") || tag == "hevc":
		return "hevc"
	}
	return tag
}

// modifierOf returns the best release tag present. The highest score wins wherever it appears,
// not the last one found.
//
// A tag found only inside a longer one doesn't count: "WEB-Rip" contains "web", but it's a
// WEBRip and must score as one, and a user who sets "web-dl" to 0 means WEB-DL files too.
func (sc *Scoring) modifierOf(toks []token) (string, int) {
	type hit struct {
		mod        modifier
		start, end int
	}
	var hits []hit
	for _, m := range sc.modifiers {
		for _, start := range seqIndexes(toks, m.toks) {
			hits = append(hits, hit{m, start, start + len(m.toks)})
		}
	}
	best := hit{}
	for _, h := range hits {
		inside := slices.ContainsFunc(hits, func(o hit) bool {
			return o.start <= h.start && h.end <= o.end && o.end-o.start > h.end-h.start
		})
		if !inside && h.mod.score > best.mod.score {
			best = h
		}
	}
	return best.mod.name, best.mod.score
}

// seqIndexes returns where seq occurs in toks.
func seqIndexes(toks []token, seq []string) []int {
	var at []int
outer:
	for i := 0; i+len(seq) <= len(toks); i++ {
		for j, s := range seq {
			if toks[i+j].text != s {
				continue outer
			}
		}
		at = append(at, i)
	}
	return at
}

// Rescore ranks a stored candidate again, as Score would have had the series been as it is now
// when it was found. How it matched (by filename or subject, how many episodes, whether only
// possibly) is taken from its stored score, since the post subject a match may have needed
// isn't stored. Where its tags start is too, when the stored score records it. An older score
// doesn't, so the filename is matched again against the series' titles and episodes, eps, to
// find the code, and a filename that no longer matches (the series renamed, say) has its tags
// read from the whole name.
func (sc *Scoring) Rescore(c tv.Candidate, series SeriesRef, eps []EpisodeRef) Score {
	var old Score
	if len(c.ScoreDetail) == 0 || json.Unmarshal(c.ScoreDetail, &old) != nil {
		m, ok := MatchCandidate(series, eps, c)
		if !ok {
			m = Match{Span: 1, ByFilename: true}
		}
		return sc.Score(c, m, series)
	}
	m := Match{Span: 1, ByFilename: old.FilenameMatch, Possible: !old.Strict, Extra: strings.Fields(old.ExtraWords)}
	if !old.SingleEpisode {
		m.Span = 2
	}
	switch {
	case !old.FilenameMatch:
		// A subject match reads the whole name anyway.
	case old.Layout >= ScoreLayout:
		m.TagsFrom = old.TagsFrom
	default:
		c.Subject = ""
		if again, ok := MatchCandidate(series, eps, c); ok && again.ByFilename {
			m.TagsFrom = again.TagsFrom
		} else {
			log.Debug("stored candidate no longer matches by filename, reading tags from the whole name",
				"file", c.Filename)
		}
	}
	return sc.Score(c, m, series)
}
