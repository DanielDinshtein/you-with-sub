#!/usr/bin/env python3
"""Clean and (optionally) translate an SRT subtitle file.

Usage: translate_srt.py <input.srt> <output.srt> <target_lang> [source_lang]

Two jobs:

1. Clean YouTube's "rolling" auto-caption format. Auto-captions repeat the
   previous line and append the new one, separated by ~10ms phantom cues, e.g.

       1  00:00:03,360 --> 00:00:06,110   hi I'm Mark welcome to MTP thanks for
       2  00:00:06,110 --> 00:00:06,120   hi I'm Mark welcome to MTP thanks for
       3  00:00:06,120 --> 00:00:07,789   hi I'm Mark welcome to MTP thanks for
                                           clicking on this video please make sure

   That duplication makes subtitles look laggy/cluttered. We drop the phantom
   cues and the carried-over lines so each phrase appears once, timed to when
   it is actually spoken.

2. Translate to the target language (deep-translator, Google backend, no API
   key) when the source language differs from the target. Subtitle timing is
   preserved exactly.

Exit codes: 0 on success, non-zero on failure (the caller falls back to the
untranslated subtitle).
"""
import sys
import re

from deep_translator import GoogleTranslator


# Map our subtitle language codes to what the Google backend expects.
# Google uses legacy "iw" for Hebrew; deep-translator follows suit.
LANG_ALIASES = {"he": "iw", "iw": "iw"}


def normalize(code):
    return LANG_ALIASES.get(code, code)


class Cue:
    __slots__ = ("timing", "lines")

    def __init__(self, timing, lines):
        self.timing = timing
        self.lines = lines


TIMING_RE = re.compile(r"\d{2}:\d{2}:\d{2}[,.]\d{3}\s*-->\s*\d{2}:\d{2}:\d{2}[,.]\d{3}")


def parse_srt(text):
    """Parse SRT anchored on timing lines, so blank lines *inside* a cue (which
    YouTube's auto-caption SRT contains) don't split it. Index lines and blank
    lines are skipped."""
    lines = text.replace("\r\n", "\n").split("\n")
    cues = []
    i, n = 0, len(lines)
    while i < n:
        if not TIMING_RE.search(lines[i].strip()):
            i += 1
            continue
        timing = lines[i].strip()
        i += 1
        text_lines = []
        while i < n:
            cur = lines[i].strip()
            if TIMING_RE.search(cur):
                break
            # An index line (digits) immediately before the next timing line
            # belongs to the next cue - stop here.
            if cur.isdigit() and i + 1 < n and TIMING_RE.search(lines[i + 1].strip()):
                break
            if cur:
                text_lines.append(cur)
            i += 1
        cues.append(Cue(timing, text_lines))
    return cues


def clean_rolling(cues):
    """Collapse rolling auto-captions: drop phantom/duplicate cues and the
    carried-over lines, so each line of text is emitted once."""
    cleaned = []
    prev_lines = []
    for cue in cues:
        new_lines = [ln for ln in cue.lines if ln not in prev_lines]
        prev_lines = cue.lines
        if not new_lines:
            # Phantom or pure-duplicate cue: extend the previous cue's end so we
            # don't leave a gap, then skip it.
            if cleaned:
                cleaned[-1].timing = merge_end(cleaned[-1].timing, cue.timing)
            continue
        cleaned.append(Cue(cue.timing, new_lines))
    return cleaned


def merge_end(timing_a, timing_b):
    """Return timing_a's start with timing_b's end (both 'start --> end')."""
    try:
        start = timing_a.split("-->")[0].strip()
        end = timing_b.split("-->")[1].strip()
        return f"{start} --> {end}"
    except IndexError:
        return timing_a


def chunked(items, max_chars, max_items):
    """Group items into batches under both a character and a count budget."""
    batch, size = [], 0
    for item in items:
        ln = len(item[1]) + 1
        if batch and (size + ln > max_chars or len(batch) >= max_items):
            yield batch
            batch, size = [], 0
        batch.append(item)
        size += ln
    if batch:
        yield batch


def translate_cues(cues, target):
    """Translate cue text, sending many cues per request (joined by newlines)
    so we make a handful of HTTP calls instead of one per cue. Google preserves
    the line breaks 1:1; if a batch ever comes back with a different line count
    we fall back to per-cue translation for just that batch."""
    texts = [(i, " ".join(c.lines).strip()) for i, c in enumerate(cues)]
    translatable = [(i, t) for (i, t) in texts if t]
    translator = GoogleTranslator(source="auto", target=target)
    results = {}
    # ~4000 chars and <=50 cues per request keeps us under Google's ~5000-char
    # limit and keeps line-count drift unlikely.
    for batch in chunked(translatable, 4000, 50):
        idxs = [i for (i, _) in batch]
        srcs = [t for (_, t) in batch]
        try:
            joined = translator.translate("\n".join(srcs)) or ""
            parts = joined.split("\n")
            if len(parts) == len(srcs):
                for i, p in zip(idxs, parts):
                    results[i] = p.strip()
                continue
            print(f"line-count drift ({len(parts)} vs {len(srcs)}); per-cue fallback", file=sys.stderr)
            for i, p in zip(idxs, translator.translate_batch(srcs)):
                results[i] = (p or "").strip()
        except Exception as e:  # noqa: BLE001 - keep originals for this batch
            print(f"translate failed: {e}", file=sys.stderr)
            for i, t in zip(idxs, srcs):
                results[i] = t
    for i, cue in enumerate(cues):
        if results.get(i):
            cue.lines = [results[i]]


def main():
    if len(sys.argv) not in (4, 5):
        print("usage: translate_srt.py <in.srt> <out.srt> <target> [source]", file=sys.stderr)
        return 2
    in_path, out_path = sys.argv[1], sys.argv[2]
    target = normalize(sys.argv[3])
    source = normalize(sys.argv[4]) if len(sys.argv) == 5 else None

    with open(in_path, "r", encoding="utf-8") as f:
        cues = clean_rolling(parse_srt(f.read()))
    if not cues:
        print("no cues parsed", file=sys.stderr)
        return 1

    if source != target:
        translate_cues(cues, target)

    out_blocks = []
    for i, cue in enumerate(cues):
        out_blocks.append(f"{i + 1}\n{cue.timing}\n" + "\n".join(cue.lines) + "\n")
    with open(out_path, "w", encoding="utf-8") as f:
        f.write("\n".join(out_blocks))

    print(f"wrote {len(cues)} cues (target={target}, source={source})", file=sys.stderr)
    return 0


if __name__ == "__main__":
    sys.exit(main())
