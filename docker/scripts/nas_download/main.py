#!/usr/bin/env python3
"""Baked-in Synology Download Station API client (installed at
/opt/scripts/nas_download/main.py; see meta.json in this same directory for
the one-line summary the list_scripts MCP tool surfaces).

Queues a magnet link or direct URL for download on the NAS, or lists current
Download Station tasks. Talks to $NAS_URL using $NAS_USERNAME/$NAS_PASSWORD,
all three read from os.environ — never passed as a tool argument, so the
calling model never sees or types the NAS credential itself. These three
variables reach the container because config.yaml's sandbox.passthrough_env
names them (see internal/sandbox/argv.go's runArgv, internal/sessions/argv.go's
sessionRunArgv, and CLAUDE.md's "Credential passthrough" section) — forwarded
into both ephemeral execute_code and session containers alike, so this
script works from a single execute_code call; no create_session needed.

API quirks confirmed live against this NAS (DSM 7.x) — see
scratchpad/synology-download-station-api.md for the original investigation
and this script's own commit for a second, independent verification round:
  - Download Station has no default_destination configured, so `destination`
    is a required create() parameter, not optional — omitting it fails with
    error code 406 ("No default destination"). DEFAULT_DESTINATION below is
    where this NAS's real downloads actually live; override with
    --destination for a one-off exception.
  - task.cgi's `create` response is just {"success": true} — it does NOT
    return the new task's id. This script works around that by diffing the
    task id list before/after create() to report which task(s) actually
    appeared, rather than assuming a response shape that was never verified.
  - Uploading a raw .torrent file does not work through this API on this
    NAS (every documented variant returns error 101/120/501) — only magnet
    links and direct HTTP(S)/FTP URLs are supported here.
  - `delete` is deliberately NOT implemented in this script: live testing
    found it returns error 405 for every task under the service account
    this script authenticates as, including other users' already-finished
    downloads — a DSM-level restriction on that account, not a per-task
    fluke, and not something this script can work around. Delete stray
    tasks from the DSM Download Station UI instead.
  - TLS: the NAS presents a self-signed certificate, so verification is
    disabled here — this is a LAN appliance at an operator-supplied address
    (NAS_URL), not a public/untrusted endpoint.
"""
import argparse
import json
import os
import ssl
import sys
import urllib.error
import urllib.parse
import urllib.request

DEFAULT_DESTINATION = "video"  # the shared folder this NAS's real downloads live in
SESSION_NAME = "DownloadStation"
REQUEST_TIMEOUT = 30

# Self-signed cert on a LAN appliance the operator already trusts by address
# (NAS_URL) — mirrors `curl -k` from the API notes referenced in the
# docstring above, not a blanket "ignore TLS everywhere" choice.
_SSL_CONTEXT = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
_SSL_CONTEXT.check_hostname = False
_SSL_CONTEXT.verify_mode = ssl.CERT_NONE


class NasError(Exception):
    """Raised for a Synology API call that reached the NAS but reported failure."""


def require_env(name: str) -> str:
    value = os.environ.get(name)
    if not value:
        fail(f"{name} is not set in this session's environment. Check that "
             f"config.yaml's sessions.passthrough_env includes {name!r} and "
             "that the orchestrator's own .env defines it.")
    return value


def call(nas_url: str, path: str, params: dict) -> dict:
    url = f"{nas_url}{path}?{urllib.parse.urlencode(params)}"
    with urllib.request.urlopen(url, context=_SSL_CONTEXT, timeout=REQUEST_TIMEOUT) as resp:
        return json.load(resp)


def login(nas_url: str, username: str, password: str) -> str:
    resp = call(nas_url, "/webapi/entry.cgi", {
        "api": "SYNO.API.Auth",
        "version": "6",
        "method": "login",
        "account": username,
        "passwd": password,
        "session": SESSION_NAME,
        "format": "sid",
    })
    if not resp.get("success"):
        raise NasError(f"login failed: {resp.get('error')}")
    return resp["data"]["sid"]


def logout(nas_url: str, sid: str) -> None:
    call(nas_url, "/webapi/entry.cgi", {
        "api": "SYNO.API.Auth",
        "version": "6",
        "method": "logout",
        "session": SESSION_NAME,
        "_sid": sid,
    })


def list_tasks(nas_url: str, sid: str) -> list:
    resp = call(nas_url, "/webapi/DownloadStation/task.cgi", {
        "api": "SYNO.DownloadStation.Task",
        "version": "3",
        "method": "list",
        "additional": "detail,transfer",
        "_sid": sid,
    })
    if not resp.get("success"):
        raise NasError(f"list failed: {resp.get('error')}")
    return resp["data"]["tasks"]


def create_task(nas_url: str, sid: str, uri: str, destination: str) -> dict:
    resp = call(nas_url, "/webapi/DownloadStation/task.cgi", {
        "api": "SYNO.DownloadStation.Task",
        "version": "3",
        "method": "create",
        "uri": uri,
        "destination": destination,
        "_sid": sid,
    })
    if not resp.get("success"):
        raise NasError(f"create failed: {resp.get('error')}")
    return resp


def fail(message: str) -> None:
    print(json.dumps({"success": False, "error": message}, ensure_ascii=False))
    sys.exit(1)


def cmd_create(nas_url: str, sid: str, uri: str, destination: str) -> None:
    before_ids = {t["id"] for t in list_tasks(nas_url, sid)}
    create_task(nas_url, sid, uri, destination)
    after = list_tasks(nas_url, sid)
    new_tasks = [t for t in after if t["id"] not in before_ids]
    print(json.dumps({
        "success": True,
        "destination": destination,
        "new_tasks": new_tasks,
        "total_tasks": len(after),
    }, ensure_ascii=False, indent=2))


def cmd_list(nas_url: str, sid: str) -> None:
    print(json.dumps({"success": True, "tasks": list_tasks(nas_url, sid)}, ensure_ascii=False, indent=2))


def main() -> None:
    parser = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="command", required=True)

    p_create = sub.add_parser("create", help="Queue a magnet link or URL for download")
    p_create.add_argument("uri", help="magnet:?xt=... link, or an http(s)/ftp URL")
    p_create.add_argument("--destination", default=DEFAULT_DESTINATION,
                           help=f"Shared folder name, no leading slash (default: {DEFAULT_DESTINATION!r})")

    sub.add_parser("list", help="List current Download Station tasks")

    args = parser.parse_args()

    nas_url = require_env("NAS_URL").rstrip("/")
    username = require_env("NAS_USERNAME")
    password = require_env("NAS_PASSWORD")

    try:
        sid = login(nas_url, username, password)
    except (urllib.error.URLError, NasError) as exc:
        fail(f"could not reach or authenticate to the NAS: {exc}")
        return  # unreachable, fail() exits

    try:
        if args.command == "create":
            cmd_create(nas_url, sid, args.uri, args.destination)
        elif args.command == "list":
            cmd_list(nas_url, sid)
    except (urllib.error.URLError, NasError) as exc:
        fail(str(exc))
    finally:
        logout(nas_url, sid)


if __name__ == "__main__":
    main()
