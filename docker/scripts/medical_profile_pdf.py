#!/usr/bin/env python3
# catalog: Renders a medical.profile JSON payload into a fixed-template, branded PDF. Use instead of hand-writing reportlab/weasyprint code for this.
"""Baked-in medical.profile -> PDF renderer (installed at
/opt/scripts/medical_profile_pdf.py).

Exists for the same reason transcribe.py does: leaving PDF layout to
whatever code a calling model writes on the fly is how you get a different
document — different section order, different omissions, different
look — every single time. This script hardcodes a fixed template instead
(templates/medical_profile.html + .css, next to this file) so every render
of the same JSON schema produces the same structure and branding:
  - weasyprint (HTML/CSS -> PDF), not reportlab: a fixed template is a
    stylesheet edit, not a repeated bespoke coordinate-based layout, and
    weasyprint needs no manual font registration — fontconfig resolves
    Cyrillic automatically from the CSS font-family, unlike reportlab's
    pdfbase.ttfonts.TTFont dance (see execute_in_session's tool
    description for that contrast).
  - Section order is fixed by the template, not decided per call.
  - A section with an empty list is omitted entirely rather than rendered
    as an empty table — deterministic, not a per-call judgment call.
  - Lab results are grouped by (date, source document) before rendering:
    miranda-medical-card's own docs/adr/002-structured-profile-response.md
    documented a real incident where the same indicator name from two
    different source documents was ambiguous without the document title
    attached to each row, so every lab-result row here carries its
    documentSource.
  - Section/column labels live in one LABELS dict below, not scattered
    across the Jinja2 template, so a future per-profile-language pass (not
    implemented here — the input JSON's language is not itself declared
    anywhere in the schema yet) only has one place to touch.

Expects the exact JSON shape medical.profile (miranda-medical-card) returns
— confirmed against internal/mcpserver/profile.go's ProfileOutput struct
AND a live production payload, not just a hand-typed example (see below):
activeDiagnoses, chronicConditions, activeMedications, allergies,
vaccinations, surgeries, latestLabResults, latestVitalSigns,
nutritionGuidance — all camelCase, matching the struct's json tags exactly.
Notably: activeMedications[].dose is already a single formatted string
(e.g. "75 мг"), not separate amount/unit fields; allergies[] keys are
substance/reaction, not name; latestVitalSigns[].value is already a fully
formatted string (e.g. "120/80" for blood pressure) with no separate unit
field. Consumes the full structured payload, not a hand-summarized subset,
per docs/adr/002-structured-profile-response.md's finding that a lossy
summary silently starved a PDF-building caller of most of the data.

CAUTION for future maintainers: this script's first version was built
against a JSON example a user pasted by hand, which turned out to use a
*different*, PascalCase field naming (ActiveDiagnoses, DrugName,
DoseAmount/DoseUnit, TakenAt, DocumentTitle, ...) that does not match what
medical.profile actually returns over MCP — that version passed its own
local fixture test yet failed silently against real data (REQUIRED_KEYS
just wouldn't match, or worse, sections would render empty). Always
cross-check a hand-provided JSON sample against the producing service's
own source (internal/mcpserver/profile.go in miranda-medical-card) or a
freshly captured live payload (llm.log on the Miranda server) before
trusting it as a schema fixture.
"""
import argparse
import json
import os
import sys
from datetime import datetime, timezone
from pathlib import Path

SCRIPT_DIR = Path(__file__).resolve().parent
TEMPLATE_DIR = SCRIPT_DIR / "templates"

# Centralized labels (Russian — matches the language the source data is in
# today). Keeping every label here, rather than inline in the HTML
# template, is the one concession toward eventual per-profile-language
# rendering: swapping this dict (and the date/number formatting below) is
# the only change a future localization pass would need to make to this
# script; the template itself stays generic.
LABELS = {
    "title": "Медицинский профиль",
    "generated_at": "Документ сформирован",
    "subject": "Пациент",
    "active_diagnoses": "Активные диагнозы",
    "chronic_conditions": "Хронические заболевания",
    "active_medications": "Текущие медикаменты",
    "allergies": "Аллергии",
    "vaccinations": "Прививки",
    "surgeries": "Операции",
    "lab_results": "Лабораторные показатели",
    "vital_signs": "Витальные показатели",
    "nutrition_restrictions": "Ограничения по питанию",
    "nutrition_recommendations": "Рекомендации по питанию",
    "col_name": "Название",
    "col_diagnosed_at": "Дата постановки",
    "col_overdue": "Просрочено",
    "col_dose": "Дозировка",
    "col_frequency": "Периодичность",
    "col_started_at": "Дата начала",
    "col_performed_at": "Дата",
    "col_value": "Значение",
    "col_unit": "Ед. изм.",
    "col_taken_at": "Дата анализа",
    "col_document": "Источник",
    "col_reason": "Обоснование",
    "yes": "да",
    "no": "нет",
    "no_data": "Нет данных",
}

# Top-level keys expected in a medical.profile payload — checked so a
# malformed/truncated input fails with a clear message instead of a
# confusing Jinja2 "no attribute" error mid-render. Matches ProfileOutput's
# json tags exactly (internal/mcpserver/profile.go, miranda-medical-card).
REQUIRED_KEYS = (
    "activeDiagnoses",
    "chronicConditions",
    "activeMedications",
    "allergies",
    "vaccinations",
    "surgeries",
    "latestLabResults",
    "latestVitalSigns",
)


def format_date(value: str) -> str:
    """Render a medical.profile date string (plain 'YYYY-MM-DD', per
    formatOptionalDate in profile.go) as DD.MM.YYYY. Falls back to the raw
    string for anything that doesn't parse, rather than failing the whole
    render over one malformed date."""
    if not value:
        return ""
    try:
        dt = datetime.fromisoformat(value.replace("Z", "+00:00"))
        return dt.strftime("%d.%m.%Y")
    except ValueError:
        return value


def group_lab_results(results: list[dict]) -> list[dict]:
    """Sort lab results by (date desc, indicator name, source document) so
    same-named indicators from different source documents land next to
    each other but stay distinguishable by documentSource, per the
    ambiguity miranda-medical-card's ADR-002 documented."""
    return sorted(
        results,
        key=lambda r: (r.get("date", ""), r.get("name", ""), r.get("documentSource", "")),
        reverse=True,
    )


def normalize_diagnosis(item: dict) -> dict:
    return {
        "name": item.get("name", ""),
        "diagnosed_at": format_date(item.get("diagnosedAt", "")),
        "overdue": bool(item.get("overdue")),
    }


def normalize_medication(item: dict) -> dict:
    # dose is already a fully formatted "<amount> <unit>" string
    # (MedicationSummaryOutput.Dose, built server-side) — no
    # amount/unit split to recombine here.
    return {
        "name": item.get("name", ""),
        "dose": item.get("dose", ""),
        "frequency": item.get("frequency", ""),
        "started_at": format_date(item.get("startedAt", "")),
    }


def normalize_procedure(item: dict) -> dict:
    """Shared shape for vaccinations/surgeries — both are plain
    name+date ProcedureSummaryOutput records."""
    return {
        "name": item.get("name", ""),
        "performed_at": format_date(item.get("performedAt", "")),
    }


def normalize_allergy(item: dict) -> dict:
    return {
        "name": item.get("substance", ""),
        "detail": item.get("reaction", ""),
    }


def normalize_vital(item: dict) -> dict:
    # value is already a fully formatted string (e.g. "120/80" for blood
    # pressure, VitalSignSummaryOutput.Value) — no separate unit field.
    return {
        "name": item.get("name", ""),
        "value": item.get("value", ""),
        "taken_at": format_date(item.get("date", "")),
    }


def normalize_lab_result(item: dict) -> dict:
    value = item.get("value")
    if value in (None, ""):
        value = item.get("qualitativeValue", "")
    return {
        "name": item.get("name", ""),
        "value": value,
        "unit": item.get("unit", ""),
        "taken_at": format_date(item.get("date", "")),
        "document": item.get("documentSource", ""),
    }


def build_context(profile: dict, subject: str) -> dict:
    nutrition = profile.get("nutritionGuidance") or {}
    return {
        "labels": LABELS,
        "subject": subject,
        "generated_at": datetime.now(timezone.utc).strftime("%d.%m.%Y %H:%M UTC"),
        "active_diagnoses": [normalize_diagnosis(d) for d in profile.get("activeDiagnoses") or []],
        "chronic_conditions": [normalize_diagnosis(d) for d in profile.get("chronicConditions") or []],
        "active_medications": [normalize_medication(m) for m in profile.get("activeMedications") or []],
        "allergies": [normalize_allergy(a) for a in profile.get("allergies") or []],
        "vaccinations": [normalize_procedure(v) for v in profile.get("vaccinations") or []],
        "surgeries": [normalize_procedure(s) for s in profile.get("surgeries") or []],
        "lab_results": [normalize_lab_result(r) for r in group_lab_results(profile.get("latestLabResults") or [])],
        "vital_signs": [normalize_vital(v) for v in profile.get("latestVitalSigns") or []],
        "nutrition_restrictions": nutrition.get("restrictions") or [],
        "nutrition_recommendations": nutrition.get("recommendations") or [],
    }


def render_pdf(profile: dict, subject: str, out_path: str) -> int:
    # Imported lazily so --help doesn't pay weasyprint's import cost (it
    # shells out to fontconfig/Cairo on import) just to print usage.
    from jinja2 import Environment, FileSystemLoader, select_autoescape
    from weasyprint import HTML

    env = Environment(
        loader=FileSystemLoader(str(TEMPLATE_DIR)),
        autoescape=select_autoescape(["html"]),
    )
    template = env.get_template("medical_profile.html")
    html = template.render(**build_context(profile, subject))

    HTML(string=html, base_url=str(TEMPLATE_DIR)).write_pdf(out_path)
    return os.path.getsize(out_path)


def main() -> None:
    parser = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("profile_json", help="Path to a JSON file matching medical.profile's output shape")
    parser.add_argument("--subject", default="",
                         help="Whose profile this is (the userId/subjectId medical.profile was called "
                              "with) — ProfileOutput itself carries no such field, so pass it explicitly "
                              "if you want it shown in the document header. Omit to leave it blank.")
    parser.add_argument("--out", default=None,
                         help="Output PDF path (default: <profile_json> with .pdf extension)")
    args = parser.parse_args()

    with open(args.profile_json, "r", encoding="utf-8") as f:
        profile = json.load(f)

    missing = [k for k in REQUIRED_KEYS if k not in profile]
    if missing:
        print(f"error: input JSON is missing expected medical.profile field(s): {', '.join(missing)}",
              file=sys.stderr)
        sys.exit(1)

    out_path = args.out or str(Path(args.profile_json).with_suffix(".pdf"))
    size_bytes = render_pdf(profile, args.subject, out_path)

    print(f"pdf_path: {out_path}")
    print(f"size_bytes: {size_bytes}")


if __name__ == "__main__":
    main()
