"""Loopback-only TLS 1.3 transport with enrolled certificate fingerprints."""

from contextlib import contextmanager
import hashlib
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import sqlite3
import ssl
import sys
from threading import Thread

import rfc8785

from authorize import require
from .protocol import canonical
from .store import LIMIT


class RemoteError(ValueError):
    pass


def tls_context(ca, certificate, key, *, server):
    context = ssl.create_default_context(ssl.Purpose.CLIENT_AUTH if server else ssl.Purpose.SERVER_AUTH, cafile=str(ca))
    context.minimum_version = ssl.TLSVersion.TLSv1_3
    context.verify_mode = ssl.CERT_REQUIRED
    context.load_cert_chain(str(certificate), str(key))
    return context


def rpc(endpoint, context, route, value):
    port, fingerprint = endpoint
    connection = http.client.HTTPSConnection("127.0.0.1", port, timeout=5, context=context)
    try:
        connection.connect()
        peer = connection.sock.getpeercert(binary_form=True)
        require(hashlib.sha256(peer).hexdigest() == fingerprint, "server certificate pin mismatch")
        raw = rfc8785.dumps(value)
        require(len(raw) <= LIMIT, "RPC request too large")
        connection.request("POST", "/" + route, raw, {"Content-Type": "application/json"})
        response = connection.getresponse()
        data = canonical(response.read(LIMIT + 1))
        if response.status != 200:
            raise RemoteError(data["error"])
        return data
    finally:
        connection.close()


@contextmanager
def serve(context, peers, dispatch):
    enrolled = dict(peers)

    class Handler(BaseHTTPRequestHandler):
        def setup(self):
            super().setup()
            self.connection.settimeout(5)

        def do_POST(self):
            try:
                peer = hashlib.sha256(self.connection.getpeercert(binary_form=True)).hexdigest()
                principal = enrolled.get(peer)
                require(principal is not None, "unenrolled client certificate")
                lengths = self.headers.get_all("Content-Length", [])
                require(len(lengths) == 1, "invalid RPC framing")
                size = int(lengths[0])
                require(0 <= size <= LIMIT and not self.headers.get("Transfer-Encoding"), "invalid RPC framing")
                value = canonical(self.rfile.read(size))
                result = dispatch(principal, self.path.removeprefix("/"), value)
                status = 200
            except (ValueError, RecursionError) as error:
                result, status = {"error": str(error)}, 400
            except (OSError, sqlite3.Error) as error:
                result, status = {"error": str(error)}, 503
            raw = rfc8785.dumps(result)
            if len(raw) > LIMIT:
                raw, status = b'{"error":"RPC response too large"}', 503
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def log_message(self, *_):
            pass

    # Accept raw TCP first. Run TLS handshakes with a timeout in worker threads.
    class Server(ThreadingHTTPServer):
        daemon_threads = True

        def finish_request(self, request, address):
            request.settimeout(5)
            with context.wrap_socket(request, server_side=True) as tls:
                super().finish_request(tls, address)

        def handle_error(self, request, address):
            # Negative TLS handshakes and lost delivery intentionally disconnect.
            if not isinstance(sys.exception(), OSError):
                super().handle_error(request, address)

    with Server(("127.0.0.1", 0), Handler) as server:
        thread = Thread(target=server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True)
        thread.start()
        try:
            yield server.server_port
        finally:
            server.shutdown()
            thread.join(5)
