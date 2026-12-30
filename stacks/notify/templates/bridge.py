"""Translate Alertmanager webhook JSON payloads into Apprise API calls."""

import http.client
import json
import os
import re
import signal
import ssl
import sys
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

MAX_BODY_BYTES = 1 << 20  # 1 MiB
MAX_RESPONSE_BYTES = 65536
REQUEST_TIMEOUT_SECS = 15
VALID_KEY_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,63}\Z")
VALID_TAG_RE = re.compile(r"^[A-Za-z0-9._,-]{1,128}\Z")


def sanitize_key(raw_key: str) -> str:
    """Validate an Apprise configuration key to prevent path traversal."""
    if not raw_key or not VALID_KEY_RE.match(raw_key):
        raise ValueError(f"invalid apprise key: {raw_key!r}")
    return raw_key


def sanitize_tag(raw_tag: str) -> str:
    """Validate an optional Apprise tag list."""
    if not raw_tag:
        return ""
    if not VALID_TAG_RE.match(raw_tag):
        raise ValueError(f"invalid apprise tag: {raw_tag!r}")
    return raw_tag


def build_apprise_url(base_url: str, key: str) -> str:
    """Build and validate the target Apprise /notify/<key> URL."""
    parsed = urllib.parse.urlsplit(base_url)
    if parsed.scheme not in ("http", "https") or not parsed.netloc:
        raise ValueError(f"invalid apprise base URL: {base_url!r}")
    clean_key = sanitize_key(key)
    return f"{base_url.rstrip('/')}/{clean_key}"


def map_apprise_type(status: str, severity: str) -> str:
    """Map Alertmanager status and severity to an Apprise notification type."""
    if status.lower() == "resolved":
        return "success"
    sev = severity.lower()
    if sev in ("critical", "error", "page"):
        return "failure"
    if sev in ("warning", "warn"):
        return "warning"
    return "info"


def _as_dict(value: object, field_name: str) -> dict:
    """Return value as a dict when None or dict, otherwise raise TypeError."""
    if value is None:
        return {}
    if not isinstance(value, dict):
        raise TypeError(f"field {field_name} must be a JSON object")
    return value


def format_alertmanager_payload(payload: object, karma_url: str = "") -> dict:
    """Convert an Alertmanager webhook payload into an Apprise JSON body."""
    if not isinstance(payload, dict):
        raise TypeError("payload must be a JSON object")

    status = str(payload.get("status", "firing")).lower()
    raw_alerts = payload.get("alerts")
    if raw_alerts is None:
        alerts: list[dict] = []
    elif not isinstance(raw_alerts, list):
        raise TypeError("field alerts must be a JSON array")
    else:
        alerts = [_as_dict(item, "alerts[]") for item in raw_alerts]

    common_labels = _as_dict(payload.get("commonLabels"), "commonLabels")
    common_annotations = _as_dict(payload.get("commonAnnotations"), "commonAnnotations")
    group_labels = _as_dict(payload.get("groupLabels"), "groupLabels")

    alert_name = (
        group_labels.get("alertname") or common_labels.get("alertname") or "Alert"
    )
    severity = str(common_labels.get("severity", ""))
    if not severity and alerts:
        first_labels = _as_dict(alerts[0].get("labels"), "alerts[0].labels")
        severity = str(first_labels.get("severity", ""))

    count = len(alerts)
    prefix = "RESOLVED" if status == "resolved" else "FIRING"
    title = (
        f"[{prefix}:{count}] {alert_name}" if count > 1 else f"[{prefix}] {alert_name}"
    )

    lines: list[str] = []
    common_summary = common_annotations.get("summary")
    if common_summary and count == 1:
        lines.append(str(common_summary))
    for alert in alerts:
        labels = _as_dict(alert.get("labels"), "alerts[].labels")
        annotations = _as_dict(alert.get("annotations"), "alerts[].annotations")
        name = labels.get("alertname") or alert_name
        instance = labels.get("instance")
        summary = annotations.get("summary")
        description = annotations.get("description")

        header = f"- {name}"
        if instance:
            header += f" ({instance})"
        if count > 1 or not common_summary:
            if summary:
                header += f": {summary}"
            lines.append(header)
        if description and description != summary:
            lines.append(f"  {description}")

    if not lines:
        lines.append(f"Alertmanager reported status={status} for {alert_name}.")
    if karma_url:
        lines.append(f"Dashboard: {karma_url}")

    return {
        "title": title,
        "body": "\n".join(lines),
        "type": map_apprise_type(status, severity),
    }


def forward_to_apprise(
    url: str, body: dict, timeout: int = REQUEST_TIMEOUT_SECS
) -> int:
    """POST a JSON notification to Apprise API and return the HTTP status code."""
    parsed = urllib.parse.urlsplit(url)
    if parsed.scheme not in ("http", "https") or not parsed.hostname:
        raise ValueError(f"unsupported apprise URL: {url!r}")

    path = parsed.path or "/"
    if parsed.query:
        path = f"{path}?{parsed.query}"

    conn: http.client.HTTPConnection
    if parsed.scheme == "https":
        # Python 3.12+ with explicit default SSLContext verifies server certificates.
        conn = http.client.HTTPSConnection(  # nosec B309 # nosemgrep: python.lang.security.audit.httpsconnection-detected.httpsconnection-detected
            parsed.hostname,
            parsed.port,
            timeout=timeout,
            context=ssl.create_default_context(),
        )
    else:
        conn = http.client.HTTPConnection(parsed.hostname, parsed.port, timeout=timeout)

    data = json.dumps(body).encode("utf-8")
    try:
        conn.request(
            "POST",
            path,
            body=data,
            headers={"Content-Type": "application/json"},
        )
        resp = conn.getresponse()
        resp.read(MAX_RESPONSE_BYTES)
        return resp.status
    finally:
        conn.close()


class BridgeHandler(BaseHTTPRequestHandler):
    """HTTP handler for health probes and Alertmanager webhooks."""

    apprise_base_url = os.environ.get("APPRISE_URL", "http://127.0.0.1:8000/notify")
    default_key = os.environ.get("APPRISE_KEY", "alerts")
    karma_url = os.environ.get("KARMA_URL", "")
    timeout = REQUEST_TIMEOUT_SECS

    def log_message(self, fmt: str, *args: object) -> None:
        sys.stderr.write(f"[notify-bridge] {self.address_string()} - {fmt % args}\n")

    def _send_text(self, code: int, message: str) -> None:
        encoded = message.encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "text/plain; charset=utf-8")
        self.send_header("Content-Length", str(len(encoded)))
        self.end_headers()
        self.wfile.write(encoded)

    def do_GET(self) -> None:
        parsed = urllib.parse.urlsplit(self.path)
        if parsed.path == "/healthz":
            self._send_text(200, "ok\n")
            return
        self._send_text(404, "not found\n")

    def do_POST(self) -> None:
        parsed = urllib.parse.urlsplit(self.path)
        if parsed.path not in ("/", "/webhook"):
            self._send_text(404, "not found\n")
            return

        length_header = self.headers.get("Content-Length")
        if length_header is None:
            self._send_text(411, "missing Content-Length\n")
            return
        try:
            content_length = int(length_header)
        except ValueError:
            self._send_text(400, "invalid Content-Length\n")
            return
        if content_length < 0 or content_length > MAX_BODY_BYTES:
            self._send_text(413, "payload too large\n")
            return

        raw_body = self.rfile.read(content_length)
        try:
            payload = json.loads(raw_body.decode("utf-8"))
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            self._send_text(400, f"invalid JSON: {exc}\n")
            return

        query = urllib.parse.parse_qs(parsed.query)
        key = query.get("key", [self.default_key])[0]
        tag = query.get("tag", [""])[0]

        try:
            target_url = build_apprise_url(self.apprise_base_url, key)
            clean_tag = sanitize_tag(tag)
            apprise_body = format_alertmanager_payload(payload, self.karma_url)
        except (TypeError, ValueError) as exc:
            self._send_text(400, f"{exc}\n")
            return

        if clean_tag:
            apprise_body["tag"] = clean_tag

        try:
            status = forward_to_apprise(target_url, apprise_body)
        except (http.client.HTTPException, TimeoutError, OSError) as exc:
            self.log_message("apprise request failed: %s", exc)
            self._send_text(502, "apprise request failed\n")
            return

        if status < 200 or status >= 300:
            self.log_message("apprise returned HTTP %d", status)
            self._send_text(502, f"apprise returned HTTP {status}\n")
            return

        self._send_text(200, f"forwarded (apprise HTTP {status})\n")


def main() -> None:
    port = int(os.environ.get("BRIDGE_LISTEN_PORT", "8082"))
    server = ThreadingHTTPServer(("0.0.0.0", port), BridgeHandler)
    server.daemon_threads = True

    def _shutdown(_signum: int, _frame: object) -> None:
        raise SystemExit(0)

    signal.signal(signal.SIGTERM, _shutdown)
    signal.signal(signal.SIGINT, _shutdown)
    sys.stderr.write(f"[notify-bridge] listening on :{port}\n")
    try:
        server.serve_forever()
    finally:
        server.server_close()


if __name__ == "__main__":
    main()
