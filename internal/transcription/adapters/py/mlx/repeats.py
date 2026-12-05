"""Retry only decoder windows dominated by an implausible sentence loop."""

import collections
import difflib
import itertools
import math
import os
import re
import subprocess


def tokens(text):
    return re.findall(r"[^\W_]+", text.casefold())


def loop_phrase(group):
    phrases = [tuple(tokens(s["text"])) for s in group]
    counts = collections.Counter(p for p in phrases if len(p) >= 5 and len(set(p)) >= 3)
    if not counts:
        return None
    phrase, count = counts.most_common(1)[0]
    if count < 4 or count * len(phrase) < sum(map(len, phrases)) / 2:
        return None
    # A repeated chorus or a real echo is insufficient. Require a copy
    # with both an impossible duration and collapsed decoder word times.
    for s, p in zip(group, phrases):
        words = s.get("words", [])
        if (p == phrase and 0 <= s["end"] - s["start"] <= 0.4 and words
                and sum(w["end"] == w["start"] for w in words) * 2 >= len(words)):
            return phrase
    return None


def reading(segments, duration, phrase):
    words = [w for s in segments for w in s.get("words", [])]
    if not words or any(not s.get("words") for s in segments if s["text"].strip()):
        return []
    if any(not (0 <= w["start"] <= w["end"] <= duration + 0.05) for w in words + segments):
        return []
    if words[0]["start"] > 2 or words[-1]["end"] < duration - 2:
        return []
    text = tokens(" ".join(s["text"] for s in segments))
    if len(set(text)) < 10 or len(text) > 7 * duration:
        return []
    if sum(tuple(text[i:i+len(phrase)]) == phrase for i in range(len(text))) > 1:
        return []
    if loop_phrase(segments):
        return []
    return text


def retains_replies(group, replacement):
    # A quiet one-word turn can disappear even when two long readings agree.
    # Require distinct short turns to survive in order, including repeated yeses.
    short = [tokens(s["text"]) for s in group]
    cursor = 0
    for turn in short:
        if not 1 <= len(turn) <= 4:
            continue
        # A multiword refrain interleaved with the main loop can itself be
        # decoder output. Keep at least one occurrence of that refrain.
        if len(turn) >= 3 and short.count(turn) >= 3:
            if not any(replacement[i:i+len(turn)] == turn for i in range(len(replacement))):
                return False
            continue
        for i in range(cursor, len(replacement)):
            if replacement[i:i+len(turn)] == turn:
                cursor = i + len(turn)
                break
        else:
            return False
    return True


def recover_windows(segments, retry):
    # One seek is a single Whisper decode. Keep neighboring windows intact.
    out, recovered = [], []
    for seek, rows in itertools.groupby(segments, lambda s: s.get("seek")):
        group = list(rows)
        phrase = loop_phrase(group) if seek is not None else None
        start, end = group[0]["start"], group[-1]["end"]
        if not phrase or not 4 <= end - start <= 30 or not math.isfinite(start + end):
            out.extend(group)
            continue
        try:
            primary, check = retry(start, end)
            a = reading(primary, end - start, phrase)
            b = reading(check, end - start, phrase)
            # Both readings must independently recover substantially the same
            # wording. Never concatenate them, or infer a speaker here.
            if (not a or not b or not retains_replies(group, a)
                    or difflib.SequenceMatcher(None, a, b, autojunk=False).ratio() < 0.72):
                out.extend(group)
                continue
            for s in primary:
                s["seek"] = seek
                for item in [s, *s.get("words", [])]:
                    for key in ("start", "end"):
                        item[key] = min(end, start + item[key])
            out.extend(primary)
            recovered.append(group)
        except Exception as exc:
            print("Keeping original decoder window after retry failure", type(exc).__name__)
            out.extend(group)
    return out, recovered


def retry_audio(path, model, language, start, end):
    import mlx_whisper
    import numpy as np

    # Compare a levelled reading with an unprocessed one, both without
    # the preceding decoder context. Keep the original language setting.
    def decode(audio):
        return mlx_whisper.transcribe(
            audio, path_or_hf_repo=model, language=language,
            word_timestamps=True, condition_on_previous_text=False,
            temperature=0.0, verbose=None,
        )["segments"]

    def load(filters):
        raw = subprocess.check_output([
            os.environ.get("FFMPEG_BINARY") or "ffmpeg", "-nostdin", "-v", "error",
            "-ss", str(start), "-t", str(end - start), "-i", path,
            "-af", filters, "-ac", "1", "-ar", "16000", "-f", "f32le", "pipe:1",
        ], timeout=60)
        return np.frombuffer(raw, dtype="<f4").copy()

    return decode(load("dynaudnorm=f=150:g=9:m=30")), decode(load("anull"))


def recover_result(result, path, model, archive):
    import json
    import tempfile

    language = result.get("language") or None
    segments, previous = recover_windows(
        result.get("segments", []),
        lambda a, b: retry_audio(path, model, language, a, b),
    )
    if not previous:
        return
    # Save the original decoder output privately before accepting a retry.
    try:
        with tempfile.NamedTemporaryFile(
            mode="w", dir=archive, prefix="decoder-loops-", suffix=".json", delete=False
        ) as backup:
            json.dump(previous, backup, default=float)
    except (OSError, TypeError, ValueError) as exc:
        print("Keeping original decoder output", type(exc).__name__)
        return
    result["segments"] = segments
    result["text"] = " ".join(s["text"].strip() for s in segments if s["text"].strip())
    result["recovered_windows"] = len(previous)
