import copy
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import repeats


def segment(text, start, end, seek=10, flat=False):
    tokens = text.split()
    times = [start + (end - start) * i / len(tokens) for i in range(len(tokens) + 1)]
    return dict(
        text=text, start=start, end=end, seek=seek,
        words=[dict(word=t, start=times[i + 1] if flat else times[i], end=times[i + 1])
               for i, t in enumerate(tokens)],
    )


class RetryTest(unittest.TestCase):
    def setUp(self):
        phrase = "I can't give an answer today."
        self.loop = [segment(phrase, 10, 12), segment(phrase, 12, 12.1, flat=True),
                     segment(phrase, 13, 15), segment(phrase, 15, 18)]
        self.fresh = [segment("I can't give an answer today.", 0, 2),
                      segment("Yeah.", 2, 2.3),
                      segment("Kannst du mir morgen mehr darüber sagen?", 3, 8)]

    def test_recover_once_and_rebase_every_word(self):
        before = segment("Yeah.", 9, 10, 0)
        after = segment("Yeah.", 18, 19, 20)
        result = dict(segments=[before, *self.loop, after])
        with tempfile.TemporaryDirectory() as root, patch.object(
            repeats, "retry_audio", return_value=(self.fresh, copy.deepcopy(self.fresh))
        ):
            repeats.recover_result(result, "unused", "local", root)
            self.assertEqual(json.loads(next(Path(root).glob("*.json")).read_text()), [self.loop])
        self.assertEqual(result["recovered_windows"], 1)
        self.assertEqual(result["text"].count("Yeah."), 3)
        self.assertEqual(result["segments"][2]["words"][0]["start"], 12)
        self.assertEqual(result["segments"][3]["end"], 18)
        self.assertEqual(result["segments"][-1], after)

    def test_missing_short_reply_vetoes_an_otherwise_agreed_retry(self):
        self.loop.insert(1, segment("Nein!", 11.8, 12))
        got, saved = repeats.recover_windows(self.loop, lambda *_: (self.fresh, self.fresh))
        self.assertEqual(got, self.loop)
        self.assertEqual(saved, [])

    def test_separately_timed_repetition_never_triggers_retry(self):
        self.loop[1] = segment(self.loop[0]["text"], 12, 13)
        with patch.object(repeats, "retry_audio") as retry:
            self.assertEqual(repeats.recover_windows(self.loop, retry), (self.loop, []))
            retry.assert_not_called()

    def test_single_segment_loop_recovers_words_and_keeps_emphasis(self):
        original = [segment("Really, " * 80, 10, 18, flat=True)]
        fresh = [segment("Really, really, I think that was the only thing I could do.", 0, 8)]
        result, saved = repeats.recover_windows(original, lambda *_: (fresh, copy.deepcopy(fresh)))
        self.assertEqual(saved, [original])
        self.assertEqual(result[0]["text"].lower().count("really"), 2)
        self.assertEqual(result[0]["start"], 10)

    def test_run_preserves_interjections_and_rejects_conflicting_counts(self):
        original = [segment("Yeah.", 10, 10.3), segment("No, " * 68, 10.4, 18, flat=True)]
        fresh = [segment("No, no, I know what that is too. It is a different thing.", 0, 8)]
        self.assertEqual(repeats.recover_windows(original, lambda *_: (fresh, fresh)), (original, []))
        fresh[0]["text"] = "Yeah. " + fresh[0]["text"]
        other = copy.deepcopy(fresh)
        other[0]["text"] = "No, " * 5 + other[0]["text"]
        self.assertEqual(repeats.recover_windows(original, lambda *_: (fresh, other)), (original, []))

    def test_run_across_segments_requires_collapsed_timing_in_the_repeat(self):
        chorus = [segment("There we go again today.", i, i+1) for i in range(5)]
        noise = segment("A separate bit of unrelated speech with bad timing.", 5, 5.1, flat=True)
        self.assertIsNone(repeats.collapsed_run(chorus + [noise]))
        for row in chorus:
            for word in row["words"]:
                word["end"] = word["start"]
        self.assertEqual(repeats.collapsed_run(chorus), ("there", "we", "go", "again", "today"))

    def test_disagreement_missing_audio_and_another_loop_keep_original(self):
        other = [segment("This is a completely different reading with no common words at all.", 0, 8)]
        for retry in [lambda *_: (self.fresh, other), lambda *_: ([], []),
                      lambda *_: (self.loop, self.loop), lambda *_: 1 / 0]:
            self.assertEqual(repeats.recover_windows(self.loop, retry), (self.loop, []))


if __name__ == "__main__":
    unittest.main()
