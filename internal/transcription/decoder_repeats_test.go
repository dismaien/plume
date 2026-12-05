package transcription

import (
	"reflect"
	"strings"
	"testing"

	"quill/internal/transcription/interfaces"
)

func repeatFixture() *interfaces.TranscriptResult {
	s := []interfaces.TranscriptSegment{
		{Start: 1, End: 2, Text: "Yeah, yeah, yeah."},
		{Start: 2, End: 5, Text: " I can hear you clearly."},
		{Start: 5.2, End: 5.3, Text: " I can hear you clearly."},
		{Start: 5.4, End: 8, Text: " Das ist wirklich sehr gut."},
		{Start: 8, End: 8.1, Text: " Das ist wirklich sehr gut."},
		{Start: 8.2, End: 8.5, Text: " Yeah."},
	}
	r := &interfaces.TranscriptResult{Segments: s}
	for i, seg := range s {
		r.Text += seg.Text
		start := seg.Start
		for _, w := range strings.Fields(seg.Text) {
			end := min(seg.End, start+0.45)
			r.WordSegments = append(r.WordSegments, interfaces.TranscriptWord{Word: w, Start: start, End: end})
			start = end
		}
		if i == 4 {
			r.WordSegments[len(r.WordSegments)-2].Start = 7
			r.WordSegments[len(r.WordSegments)-2].End = 7.2
		}
	}
	return r
}

func TestRemoveDecoderRepeats(t *testing.T) {
	r := repeatFixture()
	speaker := "B"
	r.WordSegments[23].Speaker = &speaker
	want := append([]interfaces.TranscriptWord{}, r.WordSegments[:8]...)
	want = append(want, r.WordSegments[13:18]...)
	want = append(want, r.WordSegments[23])
	removeDecoderRepeats(r)
	removeDecoderRepeats(r)
	if r.Text != "Yeah, yeah, yeah. I can hear you clearly. Das ist wirklich sehr gut. Yeah." || len(r.Segments) != 4 || !reflect.DeepEqual(r.WordSegments, want) || r.Metadata["collapsed_decoder_repeats_removed"] != "2" {
		t.Fatalf("inconsistent result: %+v", r)
	}
}

func TestKeepPlausibleOrAmbiguousRepeat(t *testing.T) {
	for name, change := range map[string]func(*interfaces.TranscriptResult){
		"separately timed": func(r *interfaces.TranscriptResult) { r.Segments[2].End = 7 },
		"later word":       func(r *interfaces.TranscriptResult) { r.WordSegments[12].End = 6 },
		"real word durations": func(r *interfaces.TranscriptResult) {
			for i := 8; i < 13; i++ {
				r.WordSegments[i].Start = 5.2
			}
		},
		"unrelated text": func(r *interfaces.TranscriptResult) { r.Text += " extra" },
		"missing word":   func(r *interfaces.TranscriptResult) { r.WordSegments = r.WordSegments[1:] },
		"speaker turn": func(r *interfaces.TranscriptResult) {
			a, b := "A", "B"
			r.Segments[1].Speaker = &a
			r.Segments[2].Speaker = &b
		},
		"reviewed word": func(r *interfaces.TranscriptResult) { r.WordSegments[11].SpeakerReview = true },
	} {
		t.Run(name, func(t *testing.T) {
			r := repeatFixture()
			r.Segments = r.Segments[:3]
			r.WordSegments = r.WordSegments[:13]
			r.Text = strings.Split(r.Text, " Das")[0]
			change(r)
			before := *r
			removeDecoderRepeats(r)
			if !reflect.DeepEqual(before, *r) {
				t.Fatal("changed ambiguous repeat")
			}
		})
	}
}

func TestDecoderRepeatsPreserveFormattingAndSplitTokens(t *testing.T) {
	r := repeatFixture()
	r.Text = strings.Replace(r.Text, " Das", "\n\nDas", 1)
	r.WordSegments[9].Word = "ca"
	extra := r.WordSegments[9]
	extra.Word = "n"
	r.WordSegments = append(r.WordSegments[:10:10], append([]interfaces.TranscriptWord{extra}, r.WordSegments[10:]...)...)
	removeDecoderRepeats(r)
	if r.Text != "Yeah, yeah, yeah. I can hear you clearly.\n\nDas ist wirklich sehr gut. Yeah." || len(r.WordSegments) != 14 {
		t.Fatal(r.Text)
	}
}
