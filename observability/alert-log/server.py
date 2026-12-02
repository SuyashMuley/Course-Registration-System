"""Prints Grafana alert notifications, one line per alert. Local stand-in for SNS.

Owner: Sameep. Grafana's crs-alerts contact point POSTs its webhook payload here; see
observability/grafana/provisioning/alerting/notifications.yml. Read the output with:

    docker compose -f observability/docker-compose.yml logs -f alert-log
"""

import json
from http.server import BaseHTTPRequestHandler, HTTPServer

PORT = 9099


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        try:
            payload = json.loads(body)
        except ValueError:
            print(f"unreadable notification: {body[:200]!r}", flush=True)
        else:
            for a in payload.get("alerts", []):
                labels, notes = a.get("labels", {}), a.get("annotations", {})
                print(
                    f"{a.get('status', '?').upper():<8} "
                    f"[{labels.get('severity', '-')}] {labels.get('alertname', '?')}: "
                    f"{notes.get('summary', '')}",
                    flush=True,
                )
        self.send_response(200)
        self.end_headers()

    def log_message(self, *args):  # no per-request access log, only the alert lines
        pass


if __name__ == "__main__":
    print(f"alert-log listening on :{PORT}", flush=True)
    HTTPServer(("", PORT), Handler).serve_forever()
