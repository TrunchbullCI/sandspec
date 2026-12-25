"""The shop's page: the menu, and a proof that the real app made it."""
import hashlib
import hmac
import json
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse

PORT = int(os.environ["PORT"])
TOKEN = os.environ["TOKEN"].encode()


def page(order):
    with open("data/menu.json") as f:
        menu = json.load(f)
    with open("data/orders.log", "a") as f:
        f.write(order + "\n")
    lines = [f"{name}: {price}" for name, price in menu.items()]
    lines.append("total: " + str(sum(menu.values())))
    lines.append("receipt: " + hmac.new(TOKEN, order.encode(), hashlib.sha256).hexdigest())
    return "\n".join(lines) + "\n"


class Shop(BaseHTTPRequestHandler):
    def do_GET(self):
        order = parse_qs(urlparse(self.path).query).get("order", [""])[0]
        try:
            status, body = 200, page(order)
        except Exception as e:
            print("cannot serve:", e, flush=True)
            status, body = 500, "the shop is closed\n"
        self.send_response(status)
        self.end_headers()
        self.wfile.write(body.encode())

    def log_message(self, *args):
        pass


ThreadingHTTPServer(("127.0.0.1", PORT), Shop).serve_forever()
