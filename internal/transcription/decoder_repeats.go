package transcription

import (
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"quill/internal/transcription/interfaces"
)

// Whisper can emit the preceding sentence again in a fraction of a second.
// Do this before speaker assignment splits or joins decoder segments. Never
// deduplicate rendered paragraphs, where a reply can look just like an echo.
func removeDecoderRepeats(r *interfaces.TranscriptResult) {
	if r == nil || len(r.Segments) < 2 || len(r.WordSegments) == 0 {
		return
	}
	// Alignment can split contractions or join tokens. Require the exact same
	// characters in all three representations, ignoring only whitespace.
	compact := func(s string) string { return strings.Join(strings.Fields(s), "") }
	var body strings.Builder
	ends := make([]int, len(r.Segments))
	for i, s := range r.Segments {
		body.WriteString(compact(s.Text))
		ends[i] = body.Len()
	}
	if !utf8.ValidString(r.Text) || compact(r.Text) != body.String() {
		return
	}
	var words strings.Builder
	bounds := make(map[int]int, len(r.WordSegments)+1)
	bounds[0] = 0
	for i, w := range r.WordSegments {
		v := compact(w.Word)
		if v == "" {
			return
		}
		words.WriteString(v)
		bounds[words.Len()] = i + 1
	}
	if words.String() != body.String() {
		return
	}

	// Mark only whole decoder segments with unambiguous word boundaries.
	drop := make([]bool, len(ends))
	last, removed := 0, 0
	for i := 1; i < len(r.Segments); i++ {
		lo, ok1 := bounds[ends[i-1]]
		hi, ok2 := bounds[ends[i]]
		if ok1 && ok2 && collapsedCopy(r.Segments[last], r.Segments[i], r.WordSegments[lo:hi]) {
			drop[i] = true
			removed++
		} else {
			last = i
		}
	}
	if removed == 0 {
		return
	}
	// Slice the original text so unrelated punctuation, paragraphs and
	// spacing survive. Whitespace before each deleted copy goes with it.
	cuts := map[int]int{0: 0}
	offset := 0
	for i, c := range r.Text {
		if !unicode.IsSpace(c) {
			size := utf8.RuneLen(c)
			offset += size
			if _, ok := bounds[offset]; ok {
				cuts[offset] = i + size
			}
		}
	}
	var text strings.Builder
	var kept []interfaces.TranscriptWord
	var segments []interfaces.TranscriptSegment
	start := 0
	for i, end := range ends {
		if drop[i] {
			text.WriteString(r.Text[cuts[start]:cuts[ends[i-1]]])
			kept = append(kept, r.WordSegments[bounds[start]:bounds[ends[i-1]]]...)
			start = end
		} else {
			segments = append(segments, r.Segments[i])
		}
	}
	text.WriteString(r.Text[cuts[start]:])
	r.Text = text.String()
	r.Segments = segments
	r.WordSegments = append(kept, r.WordSegments[bounds[start]:]...)
	if r.Metadata == nil {
		r.Metadata = map[string]string{}
	}
	r.Metadata["collapsed_decoder_repeats_removed"] = strconv.Itoa(removed)
}

func collapsedCopy(prev, s interfaces.TranscriptSegment, words []interfaces.TranscriptWord) bool {
	if prev.End-prev.Start < 1 || s.Start < prev.End || s.Start-prev.End > 1 || s.End < s.Start || s.End-s.Start > 0.4 || len(words) < 4 {
		return false
	}
	if prev.Speaker != nil || s.Speaker != nil {
		return false
	}
	tokens := func(text string) []string {
		return strings.FieldsFunc(strings.ToLower(text), func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsNumber(c) })
	}
	t := tokens(s.Text)
	if len(t) < 4 || !slices.Equal(t, tokens(prev.Text)) {
		return false
	}
	distinct := map[string]bool{}
	for _, v := range t {
		distinct[v] = true
	}
	if len(distinct) < 3 {
		return false
	}
	// Some aligned words snap back into the first occurrence. Require at least
	// half the words to have no independent time, including at least one
	// collapsed timestamp in the extra segment.
	flat, back := 0, 0
	for _, w := range words {
		if w.Speaker != nil || w.SpeakerReview || w.Start < prev.Start || w.End < w.Start || w.End > s.End+0.05 {
			return false
		}
		if w.End-w.Start <= 0.01 && w.Start >= s.Start-0.05 {
			flat++
		} else if w.End <= prev.End {
			back++
		}
	}
	return flat > 0 && (flat+back)*2 >= len(words)
}
