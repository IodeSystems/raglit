#!/usr/bin/env python3
"""Fake `claude -p` for the mocked agent-ab run: recorded-shaped, no model.

Drop this on PATH as `claude` (ahead of any real one) and run.py's arms
invoke it exactly as they would the real CLI. It parses the prompt it is
handed -- the no-tool probe, or "Question: ..." -- and emits
--output-format stream-json events in the shape run.py parses: one
tool_use, one tool_result, then a result event carrying usage, turns and
cost. The answer and the tool_result are canned per question and per arm
(grep: grep-style file:line hits; raglit: a search-hit payload), keyed by
the question text in questions.json.

Canned answers are chosen to score correct, and canned tool_result sizes
are chosen (grep's longer than raglit's), so the run exercises the
harness, scoring, summary.md shape and the per-arm accounting. It proves
nothing about a real model's answers, real retrieval, or the 2.0x trim
bound at 321 files: those need a live run.
"""
import json
import os
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
QUESTIONS_PATH = Path(os.environ.get("MOCKCLAUDE_QUESTIONS", HERE / "questions.json"))
QUESTIONS = {q["q"]: q for q in json.loads(QUESTIONS_PATH.read_text())}

# id -> (answer, grep tool_result, raglit tool_result)
RECORDED = {
    "vesting": (
        "You have earned 50% of the employer 401(k) match after two years.",
        "hr/benefits-faq.md:9:50% after two years, 75% after three years and 100% after four years. Your\n"
        "hr/benefits-faq.md:7:**When is the match mine?**\n"
        "hr/benefits-faq.md:3:**Is there a retirement plan?**\n"
        "hr/benefits-faq.md:5:Yes, a 401(k). Thornbury matches 100% of the first 4% of salary you\n"
        "hr/benefits-faq.md:6:contribute.",
        '{"hits": [{"title": "Benefits FAQ", "path": "hr/benefits-faq.md", '
        '"snippet": "50% after two years, 75% after three years and 100% after four years.", '
        '"score": 0.82}]}'),
    "api-limit": (
        "The v2 public API allows 600 requests per minute.",
        "eng/api/rate-limits.md:10:| v2 | 600 | 50 |\n"
        "eng/api/rate-limits.md:8:| version | requests/min | burst |\n"
        "eng/api/rate-limits.md:9:| v1 | 300 | 25 |\n"
        "eng/api/rate-limits.md:11:| v3 (beta) | 1200 | 100 |\n"
        "eng/api/rate-limits.md:4:The limits below apply per API key, per minute, on every tier.",
        '{"hits": [{"title": "API rate limits", "path": "eng/api/rate-limits.md", '
        '"snippet": "| v2 | 600 | 50 |", "score": 0.88}]}'),
    "sessions-now": (
        "Web sessions are stored in signed, encrypted cookies today.",
        "eng/adr/0012-retire-redis.md:13:Move web sessions to signed, encrypted cookies (stateless). Nothing is stored\n"
        "eng/adr/0012-retire-redis.md:10:Status: Accepted\n"
        "eng/adr/0012-retire-redis.md:5:We retired the Redis session store in favour of stateless cookies.\n"
        "eng/adr/0009-redis-sessions.md:8:Web sessions are stored in Redis. (Superseded by ADR 0012.)",
        '{"hits": [{"title": "ADR 0012: retire Redis", "path": "eng/adr/0012-retire-redis.md", '
        '"snippet": "Move web sessions to signed, encrypted cookies (stateless).", "score": 0.91}]}'),
    "leave-current": (
        "The company gives 16 weeks of paid parental leave right now.",
        "hr/handbook-2025.md:18:Birth and non-birth parents receive 16 weeks of paid parental leave, to be\n"
        "hr/handbook-2025.md:17:## Parental leave\n"
        "hr/handbook-2024.md:18:Birth and non-birth parents receive 12 weeks of paid parental leave.\n"
        "hr/handbook-2025-DRAFT-v3.md:18:Birth and non-birth parents receive 20 weeks of paid parental leave. (Draft, unadopted.)",
        '{"hits": [{"title": "Handbook 2025", "path": "hr/handbook-2025.md", '
        '"snippet": "Birth and non-birth parents receive 16 weeks of paid parental leave.", '
        '"score": 0.86}]}'),
}


def emit(ev):
    print(json.dumps(ev), flush=True)


def answer(prompt, arm):
    """Return (answer, tool_name, tool_result, input_tokens, turns)."""
    if "Reply with the word OK" in prompt:
        return "OK", None, "", 1200 if arm == "grep" else 3400, 1
    qtext = prompt.rsplit("Question: ", 1)[-1].strip()
    q = QUESTIONS.get(qtext)
    if q and q["id"] in RECORDED:
        text, grep_result, raglit_result = RECORDED[q["id"]]
        if arm == "raglit":
            return text, "mcp__raglit__search", raglit_result, 15000, 2
        return text, "Grep", grep_result, 8000, 2
    return ("The documents do not answer that question.", "Grep" if arm == "grep"
            else "mcp__raglit__search", "", 8000 if arm == "grep" else 15000, 2)


def main(argv):
    if "-p" not in argv:
        sys.exit("mockclaude: no -p prompt")
    prompt = argv[argv.index("-p") + 1]
    arm = "raglit" if any(a.endswith("mcp-raglit.json") for a in argv) \
        or any("mcp__raglit__" in a for a in argv) else "grep"
    text, tool, result, input_tokens, turns = answer(prompt, arm)
    if tool:
        emit({"type": "assistant", "message": {"role": "assistant", "content": [
            {"type": "tool_use", "id": "toolu_1", "name": tool,
             "input": {"query": "mocked"} if arm == "raglit" else {"pattern": "mocked"}}]}})
        emit({"type": "user", "message": {"role": "user", "content": [
            {"type": "tool_result", "tool_use_id": "toolu_1", "content": result}]}})
    emit({"type": "result", "subtype": "success", "is_error": False, "result": text,
          "num_turns": turns, "total_cost_usd": 0.002,
          "usage": {"input_tokens": input_tokens, "cache_creation_input_tokens": 0,
                    "cache_read_input_tokens": 0, "output_tokens": 40}})
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
