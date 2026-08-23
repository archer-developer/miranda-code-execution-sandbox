#!/usr/bin/env python3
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
  - Lab results are grouped by (taken date, source document) before
    rendering: miranda-medical-card's own docs/adr/002-structured-profile-
    response.md documented a real incident where the same indicator name
    from two different source documents was ambiguous without the
    document title attached to each row, so every lab-result row here
    carries its DocumentTitle.
  - Section/column labels live in one LABELS dict below, not scattered
    across the Jinja2 template, so a future per-profile-language pass (not
    implemented here — the input JSON's language is not itself declared
    anywhere in the schema yet) only has one place to touch.

Expects the exact JSON shape medical.profile (miranda-medical-card) returns:
ActiveDiagnoses, ChronicConditions, ActiveMedications, Allergies,
Vaccinations, Surgeries, LatestLabResults, LatestVitalSigns,
NutritionGuidance (each a list of objects, or for NutritionGuidance a
Restrictions/Recommendations pair) — see that repo's
internal/mcpserver/profile.go for the authoritative field list. Consumes
the full structured payload, not a hand-summarized subset, per the same
ADR's finding that a lossy summary silently starved a PDF-building caller
of most of the data.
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
# confusing Jinja2 "no attribute" error mid-render.
REQUIRED_KEYS = (
    "ActiveDiagnoses",
    "ChronicConditions",
    "ActiveMedications",
    "Allergies",
    "Vaccinations",
    "Surgeries",
    "LatestLabResults",
    "LatestVitalSigns",
)


def format_date(value: str) -> str:
    """Render an RFC3339 timestamp (as medical.profile emits, e.g.
    '2026-08-11T00:00:00Z') as a plain DD.MM.YYYY date. Falls back to the
    raw string for anything that doesn't parse, rather than failing the
    whole render over one malformed date."""
    if not value:
        return ""
    try:
        dt = datetime.fromisoformat(value.replace("Z", "+00:00"))
        return dt.strftime("%d.%m.%Y")
    except ValueError:
        return value


def group_lab_results(results: list[dict]) -> list[dict]:
    """Sort lab results by (taken date desc, indicator name, document
    title) so same-named indicators from different source documents land
    next to each other but stay distinguishable by DocumentTitle, per the
    ambiguity miranda-medical-card's ADR-002 documented."""
    return sorted(
        results,
        key=lambda r: (r.get("TakenAt", ""), r.get("IndicatorName", ""), r.get("DocumentTitle", "")),
        reverse=True,
    )


def normalize_diagnosis(item: dict) -> dict:
    return {
        "name": item.get("Name", ""),
        "diagnosed_at": format_date(item.get("DiagnosedAt", "")),
        "overdue": bool(item.get("Overdue")),
    }


def normalize_medication(item: dict) -> dict:
    amount = item.get("DoseAmount") or 0
    unit = item.get("DoseUnit") or ""
    dose = f"{amount:g} {unit}".strip() if amount else unit
    return {
        "name": item.get("DrugName", ""),
        "dose": dose,
        "frequency": item.get("Frequency", ""),
        "started_at": format_date(item.get("StartedAt", "")),
    }


def normalize_procedure(item: dict) -> dict:
    """Shared shape for Vaccinations/Surgeries — both are plain
    name+date "procedure" records in the example payload."""
    return {
        "name": item.get("Name", ""),
        "performed_at": format_date(item.get("PerformedAt", "")),
    }


def normalize_allergy(item: dict) -> dict:
    # NOTE: the fixture used to build this script has an empty Allergies
    # array, so these field names (Name/Substance/Allergen, Reaction,
    # Severity) are a best-effort guess at medical.profile's
    # AllergySummaryOutput shape, not confirmed against a populated
    # example. Adjust here (only here) once a real payload is available.
    name = item.get("Name") or item.get("Substance") or item.get("Allergen") or ""
    extra = ", ".join(
        str(item[k]) for k in ("Reaction", "Severity") if item.get(k)
    )
    return {"name": name, "detail": extra}


def normalize_vital(item: dict) -> dict:
    # NOTE: same caveat as normalize_allergy — LatestVitalSigns is empty
    # in the fixture this script was built against, so the field names
    # below (mirroring LabResultSummaryOutput's shape) are a best-effort
    # guess, not a confirmed schema.
    return {
        "name": item.get("IndicatorName") or item.get("Name") or "",
        "value": item.get("Value") if item.get("Value") not in (None, "") else item.get("QualitativeValue", ""),
        "unit": item.get("Unit", ""),
        "taken_at": format_date(item.get("TakenAt") or item.get("RecordedAt") or ""),
    }


def normalize_lab_result(item: dict) -> dict:
    value = item.get("Value") if item.get("Value") not in (None, "") else item.get("QualitativeValue", "")
    return {
        "name": item.get("IndicatorName", ""),
        "value": value,
        "unit": item.get("Unit", ""),
        "taken_at": format_date(item.get("TakenAt", "")),
        "document": item.get("DocumentTitle", ""),
    }


def build_context(profile: dict) -> dict:
    nutrition = profile.get("NutritionGuidance") or {}
    return {
        "labels": LABELS,
        "subject": profile.get("UserID", ""),
        "generated_at": datetime.now(timezone.utc).strftime("%d.%m.%Y %H:%M UTC"),
        "active_diagnoses": [normalize_diagnosis(d) for d in profile.get("ActiveDiagnoses") or []],
        "chronic_conditions": [normalize_diagnosis(d) for d in profile.get("ChronicConditions") or []],
        "active_medications": [normalize_medication(m) for m in profile.get("ActiveMedications") or []],
        "allergies": [normalize_allergy(a) for a in profile.get("Allergies") or []],
        "vaccinations": [normalize_procedure(v) for v in profile.get("Vaccinations") or []],
        "surgeries": [normalize_procedure(s) for s in profile.get("Surgeries") or []],
        "lab_results": [normalize_lab_result(r) for r in group_lab_results(profile.get("LatestLabResults") or [])],
        "vital_signs": [normalize_vital(v) for v in profile.get("LatestVitalSigns") or []],
        "nutrition_restrictions": nutrition.get("Restrictions") or [],
        "nutrition_recommendations": nutrition.get("Recommendations") or [],
    }


def render_pdf(profile: dict, out_path: str) -> int:
    # Imported lazily so --help doesn't pay weasyprint's import cost (it
    # shells out to fontconfig/Cairo on import) just to print usage.
    from jinja2 import Environment, FileSystemLoader, select_autoescape
    from weasyprint import HTML

    env = Environment(
        loader=FileSystemLoader(str(TEMPLATE_DIR)),
        autoescape=select_autoescape(["html"]),
    )
    template = env.get_template("medical_profile.html")
    html = template.render(**build_context(profile))

    HTML(string=html, base_url=str(TEMPLATE_DIR)).write_pdf(out_path)
    return os.path.getsize(out_path)


def main() -> None:
    parser = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("profile_json", help="Path to a JSON file matching medical.profile's output shape")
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
    size_bytes = render_pdf(profile, out_path)

    print(f"pdf_path: {out_path}")
    print(f"size_bytes: {size_bytes}")


if __name__ == "__main__":
    main()
