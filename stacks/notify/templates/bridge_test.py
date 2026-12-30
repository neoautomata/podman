"""Unit and HTTP integration tests for the Alertmanager-to-Apprise webhook bridge."""

import http.client
import importlib.util
import json
import pathlib
import socket
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

BRIDGE_PATH = pathlib.Path(__file__).with_name("bridge.py")
SPEC = importlib.util.spec_from_file_location("bridge", BRIDGE_PATH)
if SPEC is None or SPEC.loader is None:
    raise RuntimeError(f"failed to load module spec from {BRIDGE_PATH}")
bridge = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(bridge)


class BridgeTest(unittest.TestCase):
    def test_sanitize_key(self) -> None:
        self.assertEqual(bridge.sanitize_key("alerts"), "alerts")
        self.assertEqual(bridge.sanitize_key("infra_1-prod.key"), "infra_1-prod.key")
        for bad in (
            "",
            ".",
            "..",
            ".hidden",
            "../etc",
            "a/b",
            "key with space",
            "a?b=c",
            "alerts\n",
        ):
            with self.assertRaises(ValueError):
                bridge.sanitize_key(bad)

    def test_sanitize_tag(self) -> None:
        self.assertEqual(bridge.sanitize_tag(""), "")
        self.assertEqual(bridge.sanitize_tag("critical,infra"), "critical,infra")
        for bad in ("../bad", "tag with space", "a;b", "infra\n"):
            with self.assertRaises(ValueError):
                bridge.sanitize_tag(bad)

    def test_build_apprise_url(self) -> None:
        self.assertEqual(
            bridge.build_apprise_url("http://127.0.0.1:8000/notify/", "alerts"),
            "http://127.0.0.1:8000/notify/alerts",
        )
        with self.assertRaises(ValueError):
            bridge.build_apprise_url("file:///etc/passwd", "alerts")

    def test_map_apprise_type(self) -> None:
        self.assertEqual(bridge.map_apprise_type("resolved", "critical"), "success")
        self.assertEqual(bridge.map_apprise_type("firing", "critical"), "failure")
        self.assertEqual(bridge.map_apprise_type("firing", "warning"), "warning")
        self.assertEqual(bridge.map_apprise_type("firing", "info"), "info")
        self.assertEqual(bridge.map_apprise_type("firing", ""), "info")

    def test_format_single_firing_alert(self) -> None:
        payload = {
            "status": "firing",
            "groupLabels": {"alertname": "HostDiskSpaceCritical"},
            "commonLabels": {
                "alertname": "HostDiskSpaceCritical",
                "severity": "critical",
            },
            "commonAnnotations": {"summary": "Disk usage above 95%"},
            "alerts": [
                {
                    "labels": {
                        "alertname": "HostDiskSpaceCritical",
                        "instance": "host1",
                    },
                    "annotations": {
                        "summary": "Disk usage above 95%",
                        "description": "Filesystem / is 96.2% full.",
                    },
                }
            ],
        }
        out = bridge.format_alertmanager_payload(payload, "https://alerts.example.com")
        self.assertEqual(out["title"], "[FIRING] HostDiskSpaceCritical")
        self.assertEqual(out["type"], "failure")
        self.assertIn("Disk usage above 95%", out["body"])
        self.assertIn("Filesystem / is 96.2% full.", out["body"])
        self.assertIn("Dashboard: https://alerts.example.com", out["body"])

    def test_format_multiple_resolved_alerts(self) -> None:
        payload = {
            "status": "resolved",
            "groupLabels": {"alertname": "HostTargetDown"},
            "commonLabels": {"alertname": "HostTargetDown", "severity": "critical"},
            "alerts": [
                {
                    "labels": {"alertname": "HostTargetDown", "instance": "a"},
                    "annotations": {"summary": "a down"},
                },
                {
                    "labels": {"alertname": "HostTargetDown", "instance": "b"},
                    "annotations": {"summary": "b down"},
                },
            ],
        }
        out = bridge.format_alertmanager_payload(payload)
        self.assertEqual(out["title"], "[RESOLVED:2] HostTargetDown")
        self.assertEqual(out["type"], "success")
        self.assertIn("- HostTargetDown (a): a down", out["body"])
        self.assertIn("- HostTargetDown (b): b down", out["body"])

    def test_format_rejects_malformed_types(self) -> None:
        for bad in (
            ["not-a-dict"],
            {"alerts": "not-a-list"},
            {"alerts": ["not-a-dict"]},
            {"groupLabels": []},
            {"alerts": [{"labels": "bad"}]},
        ):
            with self.assertRaises(TypeError):
                bridge.format_alertmanager_payload(bad)


class BridgeHTTPTest(unittest.TestCase):
    def setUp(self) -> None:
        self.received: list[tuple[str, dict]] = []
        self.apprise_status = 200
        test_case = self

        class StubAppriseHandler(BaseHTTPRequestHandler):
            def log_message(self, fmt: str, *args: object) -> None:
                return

            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0"))
                body = json.loads(self.rfile.read(length).decode("utf-8"))
                test_case.received.append((self.path, body))
                self.send_response(test_case.apprise_status)
                self.send_header("Content-Length", "2")
                self.end_headers()
                self.wfile.write(b"ok")

        self.apprise_server = ThreadingHTTPServer(("127.0.0.1", 0), StubAppriseHandler)
        self.apprise_thread = threading.Thread(
            target=self.apprise_server.serve_forever, daemon=True
        )
        self.apprise_thread.start()
        apprise_port = self.apprise_server.server_port

        handler_cls = type(
            "ConfiguredBridgeHandler",
            (bridge.BridgeHandler,),
            {
                "apprise_base_url": f"http://127.0.0.1:{apprise_port}/notify",
                "default_key": "alerts",
                "karma_url": "https://alerts.example.test",
                "log_message": lambda _self, _fmt, *_args: None,
            },
        )

        self.bridge_server = ThreadingHTTPServer(("127.0.0.1", 0), handler_cls)
        self.bridge_thread = threading.Thread(
            target=self.bridge_server.serve_forever, daemon=True
        )
        self.bridge_thread.start()
        self.bridge_port = self.bridge_server.server_port

    def tearDown(self) -> None:
        self.bridge_server.shutdown()
        self.bridge_server.server_close()
        self.apprise_server.shutdown()
        self.apprise_server.server_close()

    def _request(
        self,
        method: str,
        path: str,
        body: bytes | None = None,
        port: int | None = None,
    ) -> tuple[int, str]:
        target_port = self.bridge_port if port is None else port
        conn = http.client.HTTPConnection("127.0.0.1", target_port, timeout=5)
        try:
            headers = {"Content-Type": "application/json"} if body is not None else {}
            conn.request(method, path, body=body, headers=headers)
            resp = conn.getresponse()
            text = resp.read().decode("utf-8")
            return resp.status, text
        finally:
            conn.close()

    def _raw_post(
        self, path: str, headers: dict[str, str] | None = None
    ) -> tuple[int, str]:
        conn = http.client.HTTPConnection("127.0.0.1", self.bridge_port, timeout=5)
        try:
            conn.putrequest("POST", path)
            for name, value in (headers or {}).items():
                conn.putheader(name, value)
            conn.endheaders()
            resp = conn.getresponse()
            text = resp.read().decode("utf-8")
            return resp.status, text
        finally:
            conn.close()

    def test_healthz_and_not_found(self) -> None:
        code, body = self._request("GET", "/healthz")
        self.assertEqual(code, 200)
        self.assertEqual(body, "ok\n")

        code, _ = self._request("GET", "/missing")
        self.assertEqual(code, 404)

        code, _ = self._request("POST", "/other", b"{}")
        self.assertEqual(code, 404)

    def test_post_forwards_alert_to_apprise(self) -> None:
        payload = json.dumps(
            {
                "status": "firing",
                "groupLabels": {"alertname": "DiskFull"},
                "commonLabels": {"severity": "critical"},
                "alerts": [
                    {
                        "labels": {"alertname": "DiskFull", "instance": "srv1"},
                        "annotations": {"summary": "Disk > 95%"},
                    }
                ],
            }
        ).encode("utf-8")
        code, _ = self._request("POST", "/?key=ops&tag=infra", payload)
        self.assertEqual(code, 200)
        self.assertEqual(len(self.received), 1)
        req_path, req_body = self.received[0]
        self.assertEqual(req_path, "/notify/ops")
        self.assertEqual(req_body["tag"], "infra")
        self.assertEqual(req_body["type"], "failure")

    def test_post_rejects_bad_inputs_and_propagates_502(self) -> None:
        code, _ = self._raw_post("/")
        self.assertEqual(code, 411)

        code, _ = self._raw_post(
            "/", {"Content-Length": str(bridge.MAX_BODY_BYTES + 1)}
        )
        self.assertEqual(code, 413)

        code, _ = self._request("POST", "/?key=..", b"{}")
        self.assertEqual(code, 400)

        code, _ = self._request("POST", "/?key=alerts%0A", b"{}")
        self.assertEqual(code, 400)

        code, _ = self._request("POST", "/?tag=infra%0A", b"{}")
        self.assertEqual(code, 400)

        code, _ = self._request("POST", "/", b"{not-json")
        self.assertEqual(code, 400)

        code, _ = self._request("POST", "/", b'{"alerts": ["bad"]}')
        self.assertEqual(code, 400)

        self.apprise_status = 500
        code, _ = self._request("POST", "/", b'{"status":"firing","alerts":[]}')
        self.assertEqual(code, 502)

    def test_post_returns_502_on_upstream_connection_refused(self) -> None:
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
            sock.bind(("127.0.0.1", 0))
            closed_port = sock.getsockname()[1]

        handler_cls = type(
            "RefusedBridgeHandler",
            (bridge.BridgeHandler,),
            {
                "apprise_base_url": f"http://127.0.0.1:{closed_port}/notify",
                "default_key": "alerts",
                "karma_url": "",
                "log_message": lambda _self, _fmt, *_args: None,
            },
        )
        server = ThreadingHTTPServer(("127.0.0.1", 0), handler_cls)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            code, body = self._request(
                "POST",
                "/",
                b'{"status":"firing","alerts":[]}',
                port=server.server_port,
            )
            self.assertEqual(code, 502)
            self.assertEqual(body, "apprise request failed\n")
        finally:
            server.shutdown()
            server.server_close()


if __name__ == "__main__":
    unittest.main()
