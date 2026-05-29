#!/usr/bin/env python3
"""Translate an SRT subtitle file to a target language.

Usage: translate_srt.py <input.srt> <output.srt> <target_lang>

Uses deep-translator's Google backend (no API key). Subtitle timing is
preserved exactly; only the text lines are translated. Cues are translated in
batches to stay under Google's per-request size limit and to keep the number of
requests reasonable.

Exit codes: 0 on success, non-zero on failure (the caller falls back to the
untranslated subtitle).
"""
import sys
import re

from deep_translator import GoogleTranslator


# Map our subtitle language codes to what the Google backend expects.
# Google uses legacy "iw" for Hebrew; deep-translator follows suit.
LANG_ALIASES = {
    "he": "iw",
    "iw": "iw",
}


def normalize(code):
    return LANG_ALIASES.get(code, code)


class Cue:
    __slots__ = ("index", "timing", "lines")

    def __init__(self, index, timing, lines):
        self.index = index
        self.timing = timing
        self.lines = lines


def parse_srt(text):
    """Parse SRT into a list of Cue. Tolerant of \r\n and stray blank lines."""
    blocks = re.split(r"\n\s*\n", text.replace("\r\n", "\n").strip())
    cues = []
    for block in blocks:
        rows = block.split("\n")
        if len(rows) < 2:
            continue
        # rows[0] = index, rows[1] = timing, rest = text
        index = rows[0].strip()
        timing = rows[1].strip()
        if "-->" not in timing:
            # Some files omit the numeric index; shift.
            if "-->" in index:
                timing = index
                lines = rows[1:]
                cues.append(Cue(str(len(cues) + 1), timing, lines))
            continue
        lines = rows[2:]
        cues.append(Cue(index, timing, lines))
    return cues


def chunked(items, max_chars):
    """Yield lists of (i, text) whose total length stays under max_chars."""
    batch, size = [], 0
    for item in items:
        ln = len(item[1]) + 1
        if batch and size + ln > max_chars:
            yield batch
            batch, size = [], 0
        batch.append(item)
        size += ln
    if batch:
        yield batch


def main():
    if len(sys.argv) != 4:
        print("usage: translate_srt.py <input.srt> <output.srt> <target_lang>", file=sys.stderr)
        return 2
    in_path, out_path, target = sys.argv[1], sys.argv[2], normalize(sys.argv[3])

    with open(in_path, "r", encoding="utf-8") as f:
        cues = parse_srt(f.read())
    if not cues:
        print("no cues parsed", file=sys.stderr)
        return 1

    # One translatable string per cue (join multi-line cues with a space).
    texts = [(i, " ".join(c.lines).strip()) for i, c in enumerate(cues)]
    translatable = [(i, t) for (i, t) in texts if t]

    translator = GoogleTranslator(source="auto", target=target)
    results = {}
    # Google caps a request at ~5000 chars; stay well under.
    for batch in chunked(translatable, 4500):
        sources = [t for (_, t) in batch]
        try:
            translated = translator.translate_batch(sources)
        except Exception as e:  # noqa: BLE001 - fall back per batch
            print(f"batch translate failed: {e}", file=sys.stderr)
            translated = sources  # keep originals for this batch
        for (idx, _), out in zip(batch, translated):
            results[idx] = out if out else ""

    # Reassemble, preserving timing and index.
    out_blocks = []
    for i, cue in enumerate(cues):
        translated_text = results.get(i, " ".join(cue.lines))
        out_blocks.append(f"{i + 1}\n{cue.timing}\n{translated_text}\n")
    with open(out_path, "w", encoding="utf-8") as f:
        f.write("\n".join(out_blocks))

    print(f"translated {len(translatable)} cues -> {target}", file=sys.stderr)
    return 0


if __name__ == "__main__":
    sys.exit(main())
