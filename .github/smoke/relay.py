"""Exercise the running relay against local HTTPS endpoints on Docker DNS."""

import base64
import email
import json
import smtplib
import ssl
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs

LOGIN = "login.microsoftonline.com"
TENANT = "/11111111-1111-1111-1111-111111111111"
AUTHORITY = f"https://{LOGIN}{TENANT}"
DISCOVERY = "/v2.0/.well-known/openid-configuration"
TOKEN = "/oauth2/v2.0/token"
SENDER = "from@example.test"
RECIPIENT = "to@example.test"


class MicrosoftAPI(BaseHTTPRequestHandler):
    def reply(self, status, **data):
        body = json.dumps(data).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        assert self.headers["Host"] == LOGIN
        path = self.path.split("?")[0]
        if path == "/common/discovery/instance":
            self.reply(
                200,
                tenant_discovery_endpoint=AUTHORITY + DISCOVERY,
                metadata=[dict(preferred_network=LOGIN, preferred_cache=LOGIN, aliases=[LOGIN])],
            )
        elif path == TENANT + DISCOVERY:
            self.reply(
                200,
                authorization_endpoint=AUTHORITY + "/oauth2/v2.0/authorize",
                token_endpoint=AUTHORITY + TOKEN,
                issuer=AUTHORITY + "/v2.0",
            )
        else:
            self.send_error(404)

    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"]))
        if self.path == TENANT + TOKEN:
            assert self.headers["Host"] == LOGIN
            form = parse_qs(body.decode())
            assert form["grant_type"] == ["client_credentials"]
            assert form["client_id"] == ["test-client"]
            assert form["client_secret"] == ["dummy"]
            assert "https://graph.microsoft.com/.default" in form["scope"][0].split()
            self.reply(200, token_type="Bearer", expires_in=3600, access_token="test-token")
        elif self.path == f"/v1.0/users/{SENDER}/sendMail":
            assert self.headers["Host"] == "graph.microsoft.com"
            assert self.headers["Authorization"] == "Bearer test-token"
            assert self.headers["Content-Type"] == "text/plain"
            message = email.message_from_bytes(base64.b64decode(body, validate=True))
            assert RECIPIENT in message["To"]
            assert "test payload" in message.get_payload()
            self.server.received.append(message["Subject"])
            self.reply(503 if message["Subject"] == "unavailable" else 202)
        else:
            self.send_error(404)


def connect():
    deadline = time.monotonic() + 15
    while True:
        try:
            return smtplib.SMTP("relay", 1025, timeout=40)
        except OSError:
            if time.monotonic() >= deadline:
                raise
            time.sleep(0.2)


# Require a parseable CA bundle in the image even though the mock uses its own CA.
roots = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
roots.load_verify_locations("/tls/roots.pem")
assert roots.get_ca_certs()

tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
tls.load_cert_chain("/tls/cert", "/tls/key")
with ThreadingHTTPServer(("", 443), MicrosoftAPI) as server:
    server.socket = tls.wrap_socket(server.socket, server_side=True)
    server.received = []
    threading.Thread(target=server.serve_forever, daemon=True).start()
    cases = [("accepted", 250), ("unavailable", 451), ("recovered", 250)]
    with connect() as smtp:
        smtp.ehlo()
        assert smtp.mail(SENDER)[0] == 530
        smtp.login(SENDER, "password")
        for subject, expected in cases:
            assert smtp.mail(SENDER)[0] == 250
            assert smtp.rcpt(RECIPIENT)[0] == 250
            code, reply = smtp.data(
                f"From: {SENDER}\r\nTo: {RECIPIENT}\r\nSubject: {subject}\r\n\r\ntest payload\r\n"
            )
            assert code == expected, (subject, code, reply)
    assert server.received == [subject for subject, _ in cases], server.received
