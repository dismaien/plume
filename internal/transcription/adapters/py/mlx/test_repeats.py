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

    def test_disagreement_missing_audio_and_another_loop_keep_original(self):
        other = [segment("This is a completely different reading with no common words at all.", 0, 8)]
        for retry in [lambda *_: (self.fresh, other), lambda *_: ([], []),
                      lambda *_: (self.loop, self.loop), lambda *_: 1 / 0]:
            self.assertEqual(repeats.recover_windows(self.loop, retry), (self.loop, []))


if __name__ == "__main__":
    unittest.main()
