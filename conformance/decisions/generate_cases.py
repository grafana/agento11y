"""Writes conformance/decisions/cases.json.

Expectations are written by hand below. This script only encodes them, with the
canonical JSON rules (field order as given, Go float formatting).
"""

from __future__ import annotations

import json
import math
import sys
from decimal import Decimal

T0 = "2026-01-01T00:00:00Z"
T1 = "2026-01-01T00:00:00.250Z"
NAME = "agent.followup_gate"
PROVIDER = "example-decider"
MODEL = "decider-1"


def num(v):
    if isinstance(v, bool):
        raise TypeError
    if isinstance(v, int):
        return str(v)
    if v == 0:
        return "-0" if math.copysign(1.0, v) < 0 else "0"
    a = abs(v)
    if a < 1e-6 or a >= 1e21:
        s = repr(v)
        mant, exp = s.split("e")
        if exp.startswith("-0"):
            exp = "-" + exp[2:]
        return mant + "e" + exp
    return format(Decimal(repr(v)).normalize(), "f")


def enc(o):
    if o is None:
        return "null"
    if isinstance(o, bool):
        return "true" if o else "false"
    if isinstance(o, (int, float)):
        return num(o)
    if isinstance(o, str):
        return json.dumps(o, ensure_ascii=False).replace("\u2028", "\\u2028").replace("\u2029", "\\u2029")
    if isinstance(o, list):
        return "[" + ",".join(enc(x) for x in o) + "]"
    if isinstance(o, dict):
        return "{" + ",".join(enc(k) + ":" + enc(v) for k, v in o.items()) + "}"
    raise TypeError(type(o))


def rep(text, count, prefix=""):
    d = {"$repeat": text, "count": count}
    if prefix:
        d["prefix"] = prefix
    return d


def expand(o):
    if isinstance(o, dict):
        if "$repeat" in o:
            return o.get("prefix", "") + o["$repeat"] * o["count"]
        return {k: expand(v) for k, v in o.items()}
    if isinstance(o, list):
        return [expand(x) for x in o]
    return o


def q(key, typ, role=None, **kw):
    out = {"key": key}
    if "subject" in kw:
        out["subject"] = kw.pop("subject")
    out["type"] = typ
    if role is not None:
        out["role"] = role
    for f in ("options", "levels", "threshold", "optional", "condition", "prompt"):
        if f in kw:
            out[f] = kw.pop(f)
    assert not kw, kw
    return out


def wire_q(question):
    """Expected wire form of a valid input question: role defaults to primary."""
    out = {}
    for f in ("key", "subject", "type"):
        if f in question:
            out[f] = question[f]
    out["role"] = question.get("role", "primary")
    for f in ("options", "levels", "threshold", "optional", "condition", "prompt"):
        if f in question:
            out[f] = question[f]
    return out


def r(key, typ, **kw):
    out = {"key": key}
    if "subject" in kw:
        out["subject"] = kw.pop("subject")
    out["type"] = typ
    for f in ("value", "level", "probability", "distribution", "skipped", "skip_reason", "refused", "refusal", "reasoning"):
        if f in kw:
            out[f] = kw.pop(f)
    assert not kw, kw
    return out


def result_input(res):
    """Fixture result input: the wire result without type."""
    return {k: v for k, v in res.items() if k != "type"}


VERDICT_OPTS = ["now", "later", "never"]


def start(**kw):
    s = {"name": NAME, "provider": PROVIDER, "model": MODEL}
    s.update(kw)
    s["started_at"] = T0
    return s


def end(**kw):
    e = dict(kw)
    e["completed_at"] = T1
    return e


def base_attrs(name=NAME, model=MODEL, id_="{uuidv7}"):
    a = {
        "gen_ai.operation.name": "decision",
        "agento11y.record": "true",
        "agento11y.decision.id": id_,
        "agento11y.decision.name": name,
        "gen_ai.provider.name": PROVIDER,
    }
    if model:
        a["gen_ai.request.model"] = model
    return a


def ans(key, typ, answer, role="primary", answered_by="model", value=1, name=NAME):
    return {
        "attributes": {
            "agento11y.decision.name": name,
            "agento11y.decision.question.key": key,
            "agento11y.decision.question.type": typ,
            "agento11y.decision.question.role": role,
            "agento11y.decision.answer": answer,
            "agento11y.decision.answered_by": answered_by,
        },
        "value": value,
    }


def prob(key, typ, role="primary", answered_by="model", count=1, name=NAME):
    return {
        "attributes": {
            "agento11y.decision.name": name,
            "agento11y.decision.question.key": key,
            "agento11y.decision.question.type": typ,
            "agento11y.decision.question.role": role,
            "agento11y.decision.answered_by": answered_by,
        },
        "count": count,
    }


def outc(outcome, reason="", name=NAME):
    return {
        "attributes": {
            "agento11y.decision.name": name,
            "agento11y.decision.outcome": outcome,
            "agento11y.decision.reason_code": reason,
        },
        "value": 1,
    }


def decision_case(
    id_,
    description,
    st,
    *,
    expect_questions=None,
    expect_results=None,
    extra_attrs=None,
    answered_by="model",
    status="unset",
    error_type=None,
    error=None,
    span_name=None,
    end_input=None,
    call_error=None,
    capture_mode=None,
    metrics=None,
    input_schema_valid=True,
):
    attrs = base_attrs(name=st.get("name", NAME), model=st.get("model", ""), id_=st.get("id", "{uuidv7}"))
    attrs["agento11y.decision.answered_by"] = answered_by
    if expect_questions is not None:
        attrs["agento11y.decision.questions"] = enc(expect_questions)
    if expect_results is not None:
        attrs["agento11y.decision.results"] = enc(expect_results)
    if error_type:
        attrs["error.type"] = error_type
    for k, v in (extra_attrs or {}).items():
        attrs[k] = v
    attrs = dict(sorted(attrs.items()))
    model = st.get("model", "")
    name = span_name or (f"decision {model}" if model else f"decision {st.get('name', '')}")
    required = ["agento11y.decision.id", "agento11y.decision.name", "agento11y.decision.questions", "agento11y.decision.answered_by", "gen_ai.provider.name"]
    # A complete decision span has every required attribute, and it has results,
    # failed, or was answered without a model (policy or cache).
    complete = all(k in attrs for k in required) and (
        status == "error" or "agento11y.decision.results" in attrs or answered_by in ("policy", "cache")
    )
    case = {"id": id_, "description": description}
    if capture_mode:
        case["capture_mode"] = capture_mode
    case["start"] = st
    if call_error:
        case["call_error"] = call_error
    if end_input is not None:
        case["end"] = end_input
    duration = {
        "gen_ai.operation.name": "decision",
        "gen_ai.provider.name": PROVIDER,
        "gen_ai.request.model": model,
        "agento11y.decision.name": st.get("name", ""),
        "agento11y.decision.answered_by": answered_by,
        "error.type": error_type or "",
    }
    m = {"duration": duration}
    m.update(metrics or {})
    case["expect"] = {
        "error": error,
        "input_schema_valid": input_schema_valid,
        "complete": complete,
        "span": {"name": name, "kind": "client", "status": status, "attributes": attrs, "links": []},
        "metrics": m,
    }
    return case


cases = []

# predicate_basic
qs = [q("act", "predicate", prompt="Should the agent act now?")]
res = [r("act", "predicate", value=True, probability=0.82, distribution={"true": 0.82, "false": 0.18})]
cases.append(
    decision_case(
        "predicate_basic",
        "One predicate question. The SDK generates a UUIDv7 id and defaults the role to primary. Distribution keys follow true, false order.",
        start(questions=qs),
        end_input=end(results=[{"key": "act", "value": True, "probability": 0.82, "distribution": {"false": 0.18, "true": 0.82}}]),
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        metrics={"answers": [ans("act", "predicate", "true")], "answer_probability": [prob("act", "predicate")]},
    )
)

# choice_three_options
qs = [q("verdict", "choice", options=VERDICT_OPTS, prompt="When should the agent act?")]
res = [r("verdict", "choice", value="later", probability=0.71, distribution={"now": 0.18, "later": 0.71, "never": 0.11})]
cases.append(
    decision_case(
        "choice_three_options",
        "One choice question. Distribution keys are emitted in declared option order, not input order.",
        start(id="dec-choice-3", questions=qs),
        end_input=end(results=[{"key": "verdict", "value": "later", "probability": 0.71, "distribution": {"never": 0.11, "later": 0.71, "now": 0.18}}]),
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        metrics={"answers": [ans("verdict", "choice", "later")]},
    )
)

opts255 = [f"o{i:03d}" for i in range(1, 256)]
qs = [q("route", "choice", options=opts255)]
res = [r("route", "choice", value="o002", probability=0.5)]
cases.append(
    decision_case(
        "choice_255_options",
        "A choice question with the maximum of 255 options.",
        start(id="dec-choice-255", questions=qs),
        end_input=end(results=[result_input(res[0])]),
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        metrics={"answers": [ans("route", "choice", "o002")]},
    )
)

opts256 = [f"o{i:03d}" for i in range(1, 257)]
cases.append(
    decision_case(
        "choice_256_options_invalid",
        "256 options exceed the limit. The SDK drops the question and the result for it, records decision_invalid, and the span is not complete.",
        start(id="dec-choice-256", questions=[q("route", "choice", options=opts256)]),
        end_input=end(results=[{"key": "route", "value": "o002", "probability": 0.5}]),
        answered_by="none",
        status="error",
        error_type="decision_invalid",
        error="decision_invalid",
        input_schema_valid=False,
    )
)

levels5 = ["1", "2", "3", "4", "5"]
qs = [q("quality", "score", levels=levels5, prompt="Rate the answer from 1 to 5.")]
dist5 = {"1": 0.02, "2": 0.08, "3": 0.3, "4": 0.48, "5": 0.12}
res = [r("quality", "score", value=2.6, level=3, probability=0.48, distribution=dist5)]
cases.append(
    decision_case(
        "score_1_to_5",
        "A score question with levels 1 to 5. value is the expected zero-based level index, level is the zero-based most likely level.",
        start(id="dec-score-1", questions=qs),
        end_input=end(results=[result_input(res[0])]),
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        metrics={"answers": [ans("quality", "score", "4")], "answer_probability": [prob("quality", "score")]},
    )
)

qs = [
    q("verdict", "choice", options=VERDICT_OPTS),
    q("act", "predicate", role="shadow", threshold=0.5),
    q("basis", "predicate", role="auxiliary"),
]
res = [
    r("verdict", "choice", value="later", probability=0.71, distribution={"now": 0.18, "later": 0.71, "never": 0.11}),
    r("act", "predicate", value=False, probability=0.24),
    r("basis", "predicate", value=True, probability=0.9),
]
cases.append(
    decision_case(
        "multi_question_primary_shadow_auxiliary",
        "A primary choice, a shadow predicate, and an auxiliary predicate. The application outcome and reason code are set at span end.",
        start(id="dec-multi-1", version="v3", questions=qs),
        end_input=end(results=[result_input(x) for x in res], outcome="later", reason_code="context_cap"),
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        extra_attrs={"agento11y.decision.version": "v3", "agento11y.decision.outcome": "later", "agento11y.decision.reason_code": "context_cap"},
        metrics={
            "answers": [
                ans("verdict", "choice", "later"),
                ans("act", "predicate", "false", role="shadow"),
                ans("basis", "predicate", "true", role="auxiliary"),
            ],
            "answer_probability": [
                prob("verdict", "choice"),
                prob("act", "predicate", role="shadow"),
                prob("basis", "predicate", role="auxiliary"),
            ],
            "outcomes": [outc("later", "context_cap")],
        },
    )
)

qs = [
    q("verdict", "choice", options=VERDICT_OPTS),
    q("basis", "predicate", role="auxiliary", optional=True, condition="context_present", prompt="Does the context justify acting?"),
]
res = [
    r("verdict", "choice", value="now", probability=0.66),
    r("basis", "predicate", skipped=True, skip_reason="condition_false"),
]
cases.append(
    decision_case(
        "optional_condition_skipped",
        "An optional conditional question that was not asked. The skipped result has no value.",
        start(id="dec-skip-1", questions=qs),
        end_input=end(results=[result_input(x) for x in res]),
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        metrics={
            "answers": [ans("verdict", "choice", "now"), ans("basis", "predicate", "_skipped", role="auxiliary")],
            "answer_probability": [prob("verdict", "choice")],
        },
    )
)

qs = [q("verdict", "choice", options=VERDICT_OPTS), q("act", "predicate", role="shadow")]
res = [r("act", "predicate", value=True, probability=0.7)]
cases.append(
    decision_case(
        "primary_missing_invalid",
        "Only the shadow question has a result. Without a valid result for the primary question the SDK records decision_invalid and returns an error. The shadow result is still sent.",
        start(id="dec-noprimary-1", questions=qs),
        end_input=end(results=[result_input(res[0])]),
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        status="error",
        error_type="decision_invalid",
        error="decision_invalid",
        metrics={"answers": [ans("act", "predicate", "true", role="shadow")]},
    )
)

qs = [q("verdict", "choice", options=VERDICT_OPTS, optional=True), q("act", "predicate", role="shadow")]
cases.append(
    decision_case(
        "optional_primary_omitted",
        "The primary question is optional and has no result. That is not an error: the span keeps the shadow result and its status stays unset.",
        start(id="dec-noprimary-2", questions=qs),
        end_input=end(results=[result_input(res[0])]),
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        metrics={"answers": [ans("act", "predicate", "true", role="shadow")]},
    )
)

qs = [q("verdict", "choice", options=VERDICT_OPTS), q("basis", "predicate", role="auxiliary", optional=True)]
res = [r("verdict", "choice", value="now")]
cases.append(
    decision_case(
        "skipped_and_refused_invalid",
        "A result cannot be both skipped and refused. The SDK drops that result and returns an error. A valid primary result remains, so the span has no error.type.",
        start(id="dec-skiprefuse-1", questions=qs),
        end_input=end(results=[result_input(res[0]), {"key": "basis", "skipped": True, "refused": True}]),
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        error="decision_invalid",
        input_schema_valid=False,
        metrics={"answers": [ans("verdict", "choice", "now")]},
    )
)

qs = [q("relevant", "predicate", subject="doc-1"), q("relevant", "predicate", subject="doc-2")]
res = [
    r("relevant", "predicate", subject="doc-1", value=True, probability=0.93),
    r("relevant", "predicate", subject="doc-2", value=False, probability=1e-07),
]
cases.append(
    decision_case(
        "per_subject_predicates",
        "The same question key asked per candidate subject. Subjects are not metric attributes. A probability below 1e-6 uses exponent notation.",
        start(id="dec-subject-1", questions=qs),
        end_input=end(results=[result_input(x) for x in res]),
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        metrics={
            "answers": [ans("relevant", "predicate", "true"), ans("relevant", "predicate", "false")],
            "answer_probability": [prob("relevant", "predicate", count=2)],
        },
    )
)

qs_in = [q("relevant", "predicate", subject="doc-1"), q("relevant", "predicate", subject="doc-1", prompt="duplicate")]
res = [r("relevant", "predicate", subject="doc-1", value=True, probability=0.6)]
cases.append(
    decision_case(
        "duplicate_key_subject_invalid",
        "Two questions share key and subject. The SDK keeps the first, drops the second, and records decision_invalid. JSON Schema cannot express this rule.",
        start(id="dec-dup-1", questions=qs_in),
        end_input=end(results=[result_input(res[0])]),
        expect_questions=[wire_q(qs_in[0])],
        expect_results=res,
        status="error",
        error_type="decision_invalid",
        error="decision_invalid",
    )
)

qs = [q("verdict", "choice", options=VERDICT_OPTS)]
res = [r("verdict", "choice", value="later")]
cases.append(
    decision_case(
        "fallback_answer",
        "The decision model timed out and a chat model answered. The span status stays unset and carries no error.type.",
        start(id="dec-fallback-1", questions=qs),
        call_error="timeout",
        end_input=end(
            results=[result_input(res[0])],
            answered_by="fallback",
            outcome="later",
            reason_code="timeout_fallback",
            response_model="chat-small-1",
            usage={"input_tokens": 120, "output_tokens": 4},
        ),
        answered_by="fallback",
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        extra_attrs={
            "agento11y.decision.outcome": "later",
            "agento11y.decision.reason_code": "timeout_fallback",
            "gen_ai.response.model": "chat-small-1",
            "gen_ai.usage.input_tokens": 120,
            "gen_ai.usage.output_tokens": 4,
        },
        metrics={"answers": [ans("verdict", "choice", "later", answered_by="fallback")], "answer_probability": [], "outcomes": [outc("later", "timeout_fallback")]},
    )
)

qs = [q("verdict", "choice", options=VERDICT_OPTS)]
res = [r("verdict", "choice", value="never")]
st = start(id="dec-policy-1", questions=qs)
del st["model"]
cases.append(
    decision_case(
        "policy_answer",
        "Application code decided without a model. Without a model the span name uses the decision name.",
        st,
        end_input=end(results=[result_input(res[0])], answered_by="policy", outcome="never", reason_code="outside_hours"),
        answered_by="policy",
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        extra_attrs={"agento11y.decision.outcome": "never", "agento11y.decision.reason_code": "outside_hours"},
        metrics={"answers": [ans("verdict", "choice", "never", answered_by="policy")], "outcomes": [outc("never", "outside_hours")]},
    )
)

qs = [q("verdict", "choice", options=VERDICT_OPTS)]
cases.append(
    decision_case(
        "error_none",
        "The decision model failed and nothing answered. error.type comes from the error classifier; the message is never an attribute.",
        start(id="dec-error-1", questions=qs),
        call_error="upstream unavailable: status 503",
        end_input=end(answered_by="none", outcome="error_default"),
        answered_by="none",
        status="error",
        error_type="server_error",
        expect_questions=[wire_q(x) for x in qs],
        extra_attrs={"agento11y.decision.outcome": "error_default"},
        metrics={"answers": [], "outcomes": [outc("error_default")]},
    )
)

qs = [q("verdict", "choice", options=VERDICT_OPTS)]
for by, status, error_type, error, description in (
    ("model", "error", "decision_invalid", "decision_invalid", "A model answer needs results. Without one the SDK records decision_invalid and returns an error."),
    ("fallback", "error", "decision_invalid", "decision_invalid", "A fallback answer needs results, like a model answer."),
    ("policy", "unset", None, None, "Code that decides without a model may record only the outcome."),
    ("cache", "unset", None, None, "A reused answer may record only the outcome."),
    ("none", "error", "decision_incomplete", None, "Nothing answered and no call error was set: status ERROR with decision_incomplete. This is not a validation error."),
):
    cases.append(
        decision_case(
            f"{by}_without_results",
            f"answered_by {by} without results. {description}",
            start(id=f"dec-nores-{by}", questions=qs),
            end_input=end(answered_by=by, outcome="never"),
            answered_by=by,
            status=status,
            error_type=error_type,
            error=error,
            expect_questions=[wire_q(x) for x in qs],
            extra_attrs={"agento11y.decision.outcome": "never"},
            metrics={"answers": [], "outcomes": [outc("never")]},
        )
    )

qs = [q("verdict", "choice", options=VERDICT_OPTS, prompt="Given <events> & context,\n\twhen should the agent act?\u2028")]
res = [r("verdict", "choice", refused=True, refusal="The input is outside my scope.", reasoning="Policy forbids a verdict.")]
cases.append(
    decision_case(
        "refusal_full",
        "The model refused. Under full capture the refusal and reasoning text are sent. HTML characters are not escaped; control characters and U+2028 are.",
        start(id="dec-refusal-1", questions=qs, input="Events: deploy finished"),
        capture_mode="full",
        end_input=end(results=[result_input(res[0])]),
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        extra_attrs={"agento11y.decision.input": "Events: deploy finished"},
        metrics={"answers": [ans("verdict", "choice", "_refused")], "answer_probability": []},
    )
)

res_md = [r("verdict", "choice", refused=True, refusal="")]
qs_md = [{k: v for k, v in wire_q(qs[0]).items() if k != "prompt"}]
cases.append(
    decision_case(
        "refusal_metadata_only",
        "The same refusal under metadata_only: refusal becomes an empty string, refused stays true, prompt, reasoning, and input are dropped.",
        start(id="dec-refusal-2", questions=qs, input="Events: deploy finished"),
        capture_mode="metadata_only",
        end_input=end(results=[result_input(res[0])]),
        expect_questions=qs_md,
        expect_results=res_md,
        metrics={"answers": [ans("verdict", "choice", "_refused")]},
    )
)

qs = [
    q("verdict", "choice", options=VERDICT_OPTS, prompt="When should the agent act?"),
    q("act", "predicate", role="shadow", prompt="Should the agent act now?"),
]
res_in = [
    r("verdict", "choice", value="now", probability=0.8, reasoning="A deploy failed."),
    r("act", "predicate", value=True, probability=0.7, reasoning="Same reason."),
]
res = [r("verdict", "choice", value="now", probability=0.8), r("act", "predicate", value=True, probability=0.7)]
cases.append(
    decision_case(
        "metadata_only_drops_content",
        "metadata_only drops input, every prompt, and every reasoning. Keys, labels, values, and probabilities stay.",
        start(id="dec-md-1", questions=qs, input="Events: deploy failed"),
        capture_mode="metadata_only",
        end_input=end(results=[result_input(x) for x in res_in]),
        expect_questions=[{k: v for k, v in wire_q(x).items() if k != "prompt"} for x in qs],
        expect_results=res,
    )
)

qs = [q("verdict", "choice", options=VERDICT_OPTS, prompt=rep("p", 40000))]
res_in = [{"key": "verdict", "value": "now", "probability": 0.8, "reasoning": rep("r", 40000)}]
res = [r("verdict", "choice", value="now", probability=0.8)]
cases.append(
    decision_case(
        "too_large_truncates_prompts",
        "questions and results exceed 32 KiB because of content. The SDK drops prompt and reasoning fields and sets truncated. The input is cut to 65536 UTF-8 bytes on a character boundary.",
        start(id="dec-large-1", questions=qs, input=rep("\u00e9", 40000, prefix="a")),
        capture_mode="full",
        end_input=end(results=res_in),
        expect_questions=[{k: v for k, v in wire_q(qs[0]).items() if k != "prompt"}],
        expect_results=res,
        extra_attrs={"agento11y.decision.truncated": True, "agento11y.decision.input": rep("\u00e9", 32767, prefix="a")},
    )
)

labels = [f"label-{i:03d}-".ljust(64, "x") for i in range(1, 256)]
cases.append(
    decision_case(
        "too_large_metadata",
        "Two questions with 255 labels of 64 characters exceed 32 KiB without any content. The SDK omits questions and results and records decision_too_large.",
        start(id="dec-large-2", questions=[q("first", "choice", options=labels), q("second", "choice", options=labels)]),
        end_input=end(results=[{"key": "first", "value": labels[0]}, {"key": "second", "value": labels[1]}]),
        status="error",
        error_type="decision_too_large",
        error="decision_invalid",
    )
)

qs = [q("act", "predicate")]
res = [r("act", "predicate", value=False, probability=0.3)]
cases.append(
    decision_case(
        "custom_id_and_correlation",
        "Caller-supplied id, version, correlation id, and tags. Tag keys are sorted.",
        start(id="gate-0001", version="v3", correlation_id="work-123", tags={"team": "core", "env": "dev"}, questions=qs),
        end_input=end(results=[result_input(res[0])]),
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        extra_attrs={
            "agento11y.decision.version": "v3",
            "agento11y.decision.correlation_id": "work-123",
            "agento11y.decision.tags": enc({"env": "dev", "team": "core"}),
        },
    )
)

cases.append(
    decision_case(
        "conversation_present",
        "A decision inside a conversation, with agent identity.",
        start(id="dec-conv-1", conversation_id="conv-42", agent_name="example-agent", agent_version="1.2.0", questions=qs),
        end_input=end(results=[result_input(res[0])]),
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        extra_attrs={"gen_ai.conversation.id": "conv-42", "gen_ai.agent.name": "example-agent", "gen_ai.agent.version": "1.2.0"},
    )
)

cases.append(
    decision_case(
        "conversation_absent",
        "A decision without a conversation. The span has no gen_ai.conversation.id, and the SDK does not use the trace id instead.",
        start(id="dec-noconv-1", agent_name="example-agent", questions=qs),
        end_input=end(results=[result_input(res[0])]),
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        extra_attrs={"gen_ai.agent.name": "example-agent"},
    )
)

cases.append(
    {
        "id": "gate_off",
        "description": "Without the experimental opt-in, Go returns a no-op recorder whose Err() wraps ErrExperimentalFeatureDisabled and Python raises ExperimentalFeatureDisabledError. No span or metric is recorded.",
        "gate": False,
        "start": start(id="dec-gate-1", questions=[q("act", "predicate")]),
        "end": end(results=[{"key": "act", "value": True}]),
        "expect": {"error": "experimental_disabled", "input_schema_valid": True, "span": None, "metrics": {}},
    }
)

qs = [q("route", "choice", options=[f"o{i:02d}" for i in range(1, 41)])]
res = [r("route", "choice", value="o35", probability=0.4)]
cases.append(
    decision_case(
        "metrics_cardinality_other_bucket",
        "A choice question with 40 options. Answers outside the first 32 options are counted as _other. The span keeps the real label.",
        start(id="dec-card-1", questions=qs),
        end_input=end(results=[result_input(res[0])]),
        expect_questions=[wire_q(x) for x in qs],
        expect_results=res,
        metrics={"answers": [ans("route", "choice", "_other")], "answer_probability": [prob("route", "choice")]},
    )
)

qs = [q("act", "predicate")]
cases.append(
    decision_case(
        "end_without_result",
        "End without a result or an error records answered_by none, status ERROR, and error.type decision_incomplete.",
        start(id="dec-incomplete-1", questions=qs),
        answered_by="none",
        status="error",
        error_type="decision_incomplete",
        expect_questions=[wire_q(x) for x in qs],
        metrics={"answers": []},
    )
)

DECISION_TRACE = "0af7651916cd43dd8448eb211c80319c"
DECISION_SPAN = "b7ad6b7169203331"


def outcome_case(id_, description, outcome, *, attrs=None, links=None, error=None, metrics=None):
    span = None
    if attrs is not None:
        span = {
            "name": f"decision_outcome {outcome['name']}",
            "kind": "internal",
            "status": "unset",
            "attributes": dict(sorted(attrs.items())),
            "links": links or [],
        }
    return {
        "id": id_,
        "description": description,
        "outcome": outcome,
        "expect": {"error": error, "input_schema_valid": error is None, "span": span, "metrics": metrics or {}},
    }


cases.append(
    outcome_case(
        "outcome_with_link",
        "An outcome recorded later, with the decision span context. The outcome span links to the decision span.",
        {
            "decision_id": "gate-0001",
            "name": NAME,
            "outcome": "acted",
            "reason_code": "replied",
            "correlation_id": "work-123",
            "value": 1.5,
            "decision_span": {"trace_id": DECISION_TRACE, "span_id": DECISION_SPAN},
            "at": "2026-01-01T00:05:00Z",
        },
        attrs={
            "agento11y.record": "true",
            "agento11y.decision.outcome_of": "gate-0001",
            "agento11y.decision.name": NAME,
            "agento11y.decision.outcome": "acted",
            "agento11y.decision.reason_code": "replied",
            "agento11y.decision.correlation_id": "work-123",
            "agento11y.decision.outcome.value": 1.5,
        },
        links=[
            {
                "trace_id": DECISION_TRACE,
                "span_id": DECISION_SPAN,
                "attributes": {"agento11y.link.type": "outcome_of", "agento11y.decision.id": "gate-0001"},
            }
        ],
        metrics={"outcomes": [outc("acted", "replied")]},
    )
)

cases.append(
    outcome_case(
        "outcome_without_link",
        "An outcome recorded without the decision span context. The decision id alone joins it to the decision.",
        {"decision_id": "gate-0002", "name": NAME, "outcome": "no_reply", "at": "2026-01-01T00:05:00Z"},
        attrs={
            "agento11y.record": "true",
            "agento11y.decision.outcome_of": "gate-0002",
            "agento11y.decision.name": NAME,
            "agento11y.decision.outcome": "no_reply",
        },
        metrics={"outcomes": [outc("no_reply")]},
    )
)

cases.append(
    outcome_case(
        "outcome_invalid",
        "An outcome label that breaks the pattern. The SDK returns a validation error and records no span or metric.",
        {"decision_id": "gate-0003", "name": NAME, "outcome": "Acted!", "at": "2026-01-01T00:05:00Z"},
        error="decision_invalid",
    )
)

# Every case, in file order, so a case cannot be dropped or reordered unnoticed.
want = [
    "predicate_basic", "choice_three_options", "choice_255_options", "choice_256_options_invalid", "score_1_to_5",
    "multi_question_primary_shadow_auxiliary", "optional_condition_skipped", "primary_missing_invalid",
    "optional_primary_omitted", "skipped_and_refused_invalid", "per_subject_predicates",
    "duplicate_key_subject_invalid", "fallback_answer", "policy_answer", "error_none", "model_without_results",
    "fallback_without_results", "policy_without_results", "cache_without_results", "none_without_results",
    "refusal_full", "refusal_metadata_only", "metadata_only_drops_content", "too_large_truncates_prompts",
    "too_large_metadata", "custom_id_and_correlation", "conversation_present", "conversation_absent", "gate_off",
    "metrics_cardinality_other_bucket", "end_without_result", "outcome_with_link", "outcome_without_link",
    "outcome_invalid",
]
ids = [c["id"] for c in cases]
assert ids == want, (set(want) ^ set(ids)) or "order differs"

# The span and the recorder error agree: a span marked invalid, and a span that
# is not complete, always come with a decision_invalid error.
for c in cases:
    if "start" not in c or c["expect"]["span"] is None:
        continue
    error_type = c["expect"]["span"]["attributes"].get("error.type")
    if error_type in ("decision_invalid", "decision_too_large") or not c["expect"]["complete"]:
        assert c["expect"]["error"] == "decision_invalid", c["id"]

# Self-checks on the size rules the expectations rely on.
large = next(c for c in cases if c["id"] == "too_large_metadata")
meta = [wire_q(x) for x in large["start"]["questions"]]
assert len(enc(meta).encode()) > 32768
large1 = next(c for c in cases if c["id"] == "too_large_truncates_prompts")
full_q = [wire_q(x) for x in expand(large1["start"]["questions"])]
assert len(enc(full_q).encode()) > 32768
assert len(expand(large1["expect"]["span"]["attributes"]["agento11y.decision.input"]).encode()) == 65535

doc = {"version": 1, "cases": cases}
lines = ["{", '  "version": 1,', '  "cases": [']
for i, c in enumerate(cases):
    lines.append("    " + json.dumps(c, ensure_ascii=False, separators=(",", ":")) + ("," if i < len(cases) - 1 else ""))
lines += ["  ]", "}"]
out = "\n".join(lines) + "\n"
json.loads(out)
with open(sys.argv[1], "w", encoding="utf-8") as fh:
    fh.write(out)
print(len(cases), "cases,", len(out), "bytes")
