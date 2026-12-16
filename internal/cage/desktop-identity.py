"""Publish only the latest native Desktop account observation to its runtime."""
import hashlib
import json
import os
from pathlib import Path
import re
import runpy
import sys
import time
from uuid import UUID

color = re.compile(r"\x1b\[[0-9;]*m")
event = re.compile(r'^\[MAIN_LOG\] [\d-]+ [\d:]+ \[debug\] \[DATAPROVIDER\] (Setting|Resetting) "current-account"')
property_line = re.compile(
    r"""^  (isLoggedOut|accountUuid|organizationUuid|emailAddress|accountTaggedId|authMethod|loginMethod|billingType|accountType|organizationType|isConsoleAccount|isApiAccount|isApi|useApi|isConsole): (true|false|'[^'\\\n]*'|"[^"\\\n]*"),?$"""
)
any_property_key = re.compile(r"^  ([A-Za-z_][A-Za-z0-9_]*):\s")
DIAG_LOG_MAX_BYTES = 128 << 10
SYNTHETIC_CONSOLE_EMAIL = "cowork-3p@localhost"
SYNTHETIC_CONSOLE_TAG_PREFIX = "cowork_3p_"
CLASSIFICATION_KEYS = ("authMethod", "loginMethod", "billingType", "accountType", "organizationType")
FLAG_KEYS = ("isConsoleAccount", "isApiAccount", "isApi", "useApi", "isConsole")


def _safe_token(value):
    text = str(value or "").strip()
    if not text:
        return "none"
    return re.sub(r"[^A-Za-z0-9_/:+-]+", "_", text.replace(".", "_")).strip("_")[:48] or "none"


def _emit_diag(log_path, stderr_enabled, message):
    stamp = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    line = f"{stamp} [desktop-identity] {message}\n"
    if stderr_enabled:
        try:
            sys.stderr.write(line)
            sys.stderr.flush()
        except OSError:
            pass
    if log_path is not None:
        try:
            if not log_path.is_symlink():
                try:
                    if log_path.stat().st_size > DIAG_LOG_MAX_BYTES:
                        tail = log_path.read_bytes()[-(DIAG_LOG_MAX_BYTES // 2):]
                        _, _, tail = tail.partition(b"\n")
                        log_path.write_bytes(tail)
                except FileNotFoundError:
                    pass
                fd = os.open(log_path, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
                try:
                    os.write(fd, line.encode("utf-8"))
                finally:
                    os.close(fd)
        except OSError:
            pass


def is_synthetic_3p_console(fields):
    email = (fields.get("emailAddress") or "").strip().lower()
    tagged = (fields.get("accountTaggedId") or "").strip().lower()
    return email == SYNTHETIC_CONSOLE_EMAIL or tagged.startswith(SYNTHETIC_CONSOLE_TAG_PREFIX)


def detect_auth_method(fields):
    if is_synthetic_3p_console(fields):
        return "console"
    for flag in FLAG_KEYS:
        if fields.get(flag) == "true":
            return "console"
    for key in CLASSIFICATION_KEYS:
        value = (fields.get(key) or "").strip().lower()
        if value in ("console", "api", "api_key", "oauth_token", "anthropic_console", "claude_console", "console_api", "api_billing"):
            return "console"
    return "claude.ai"


def collect(stream, publish, diag=None):
    fields = None
    seen_keys = None
    while raw := stream.readline(4096):
        if not raw.endswith(b"\n"):
            fields = None
            seen_keys = None
            while raw and not raw.endswith(b"\n"):
                raw = stream.readline(4096)
            continue
        line = color.sub("", raw.decode("utf-8", errors="replace").rstrip("\r\n"))
        match = event.match(line)
        if match:
            fields = None
            seen_keys = None
            payload = line[match.end():]
            if match[1] == "Resetting":
                if diag:
                    diag("event=resetting_current_account")
                publish(None)
            elif payload == " to: { isLoggedOut: true }":
                if diag:
                    diag("event=current_account logged_in=false inline=true")
                publish({"logged_in": False})
            elif payload == " to: {":
                fields = {}
                seen_keys = []
            continue
        if fields is None:
            continue
        if line == "}":
            result = None
            reason = "ok"
            if fields.get("isLoggedOut") == "true":
                result = {"logged_in": False}
                reason = "logged_out"
            elif fields.get("isLoggedOut") == "false" and fields.get("emailAddress"):
                auth_method = detect_auth_method(fields)
                try:
                    account = str(UUID(fields.get("accountUuid", "")))
                    org = str(UUID(fields.get("organizationUuid", "")))
                    result = {"logged_in": True, "email": fields["emailAddress"], "organization": org, "account_uuid": account}
                    if auth_method == "console":
                        result["auth_method"] = "console"
                except ValueError:
                    org_raw = (fields.get("organizationUuid") or "").strip()
                    if auth_method == "console" and org_raw:
                        result = {"logged_in": True, "email": fields["emailAddress"], "organization": org_raw, "auth_method": "console"}
                        reason = "console_non_uuid_org"
                    else:
                        reason = "invalid_uuid"
            else:
                reason = "missing_email_or_state"
            if diag:
                mode = "console" if (result and result.get("auth_method") == "console") else ("subscription" if (result and result.get("logged_in")) else "none")
                subj8 = "none"
                if result and result.get("logged_in") and result.get("email"):
                    raw_id = result["email"].strip().lower() + "\n" + (result.get("organization") or "") + ("\nconsole" if mode == "console" else "")
                    subj8 = hashlib.sha256(raw_id.encode()).hexdigest()[:8]
                class_parts = [f"raw_{k}={_safe_token(fields[k])}" for k in CLASSIFICATION_KEYS if k in fields]
                flag_parts = [f"{k}={_safe_token(fields[k])}" for k in FLAG_KEYS if k in fields]
                extra_keys = [k for k in (seen_keys or []) if k not in fields]
                diag(
                    " ".join([
                        "event=current_account",
                        f"reason={reason}",
                        f"logged_in={bool(result and result.get('logged_in'))}",
                        f"login_mode={mode}",
                        f"has_email={bool(fields.get('emailAddress'))}",
                        f"has_account_uuid={bool(fields.get('accountUuid'))}",
                        f"has_org={bool(fields.get('organizationUuid'))}",
                        f"is_3p_synthetic={is_synthetic_3p_console(fields)}",
                        f"subj8={subj8}",
                        f"keys={','.join(seen_keys or []) or 'none'}",
                        *([f"extra_keys={','.join(extra_keys[:20])}"] if extra_keys else []),
                        *class_parts,
                        *flag_parts,
                    ])
                )
            publish(result)
            fields = None
            seen_keys = None
        elif not line.startswith("  "):
            fields = None
            seen_keys = None
        else:
            if key_match := any_property_key.match(line):
                key_name = key_match[1]
                if key_name not in seen_keys:
                    seen_keys.append(key_name)
            if item := property_line.fullmatch(line):
                fields[item[1]] = item[2].strip("'\"")


def main():
    os.umask(0o077)
    path = Path(sys.argv[1])
    temporary = path.with_suffix(".tmp")
    log_path = path.with_name("identity.log")
    stderr_enabled = os.environ.get("CAGE_DESKTOP_IDENTITY_LOG") == "1"
    diag = lambda msg: _emit_diag(log_path, stderr_enabled, msg)
    history = sys.argv[2:]
    previous = object()
    def publish(value):
        nonlocal previous
        if value != previous:
            public = {key: entry for key, entry in value.items() if key != "account_uuid"} if value else None
            temporary.write_text(json.dumps(public))
            temporary.replace(path)
            previous = value
            mode = "console" if (public and public.get("auth_method") == "console") else ("subscription" if (public and public.get("logged_in")) else "none")
            diag(f"event=published logged_in={bool(public and public.get('logged_in'))} login_mode={mode} cleared={public is None}")
            if history and value and value["logged_in"] and value.get("account_uuid"):
                config, subject = history
                auth_method = value.get("auth_method") or "claude.ai"
                raw_identity = value["email"].strip().lower() + "\n" + value["organization"] + ("\nconsole" if auth_method == "console" else "")
                if hashlib.sha256(raw_identity.encode()).hexdigest() == subject:
                    try:
                        recover = runpy.run_path(str(Path(__file__).with_name("desktop-history.py")))["recover"]
                        recover(Path.home(), Path(config), value["account_uuid"], value["organization"])
                    except OSError:
                        print("Could not restore Desktop history; will retry on the next launch.", file=sys.stderr)
    collect(sys.stdin.buffer, publish, diag=diag)


if __name__ == "__main__":
    main()
