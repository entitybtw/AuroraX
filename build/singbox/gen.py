#!/usr/bin/env python3
"""Build a sing-box config from the endpoints the VPN Support extension picked.

Input  : the extension's persisted state (selected names + endpoint keys, where
         a key is "protocol|host|port").
Output : sing-box config.json with one local SOCKS inbound per endpoint.

Port contract: the VPN Support extension hands the gateway egress exits as
socks5://127.0.0.1:1080 and binds providers to that address, so the first
endpoint MUST listen on 1080. Every further endpoint lives on 11001+.
The endpoint definitions themselves are read from a source config (the
operator's subscription export in sing-box form); an endpoint whose traffic
definition is missing is skipped and reported.

Usage:
  gen.py --state <vpn-support-state.json> --source <source.json> --out <path>
"""
import argparse
import json
import sys

BASE_PORT = 1080
EXTRA_PORT = 11001


def load(path):
    with open(path, encoding="utf-8") as fh:
        return json.load(fh)


def key_index(source):
    """Index source outbounds by "host|port" so state keys can be resolved."""
    index = {}
    for out in source.get("outbounds", []):
        host = out.get("server")
        port = out.get("server_port")
        if host and port:
            index[(str(host), str(port))] = out
    return index


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--state", required=True)
    ap.add_argument("--source", required=True)
    ap.add_argument("--out", required=True)
    ap.add_argument("--dead", default="",
                    help="comma-separated host:port pairs known to be dead; "
                         "they are dropped before port assignment so 1080 "
                         "lands on a working endpoint")
    args = ap.parse_args()

    state = load(args.state)
    source = load(args.source)
    by_addr = key_index(source)
    dead = {p.strip() for p in (args.dead or "").split(",") if p.strip()}

    names = state.get("selected") or []
    keys = state.get("selected_keys") or []
    if not keys:
        keys = [""] * len(names)

    # The extension binds providers to socks5://127.0.0.1:1080, so the first
    # usable endpoint must own that port. Any endpoint without a resolvable
    # definition is dropped before port assignment, which keeps 1080 on a
    # node that actually exists.
    resolved = []
    skipped = []
    for idx, name in enumerate(names):
        key = keys[idx] if idx < len(keys) else ""
        parts = key.split("|")
        if len(parts) != 3:
            skipped.append((name, key, "malformed endpoint key"))
            continue
        proto, host, port = parts
        if proto != "vless":
            skipped.append((name, key, "unsupported protocol " + proto))
            continue
        topic = by_addr.get((host, port))
        if not topic:
            skipped.append((name, key, "no matching outbound in source"))
            continue
        if ("%s:%s" % (host, port)) in dead:
            skipped.append((name, key, "endpoint does not proxy"))
            continue
        resolved.append((name, host, port, topic))

    inbounds, outbounds, rules, meta = [], [], [], []
    used_ports = set()

    # The VPN Support extension binds providers to socks5://127.0.0.1:1080, so
    # the first emitted endpoint owns that port. Callers that know an endpoint
    # is dead can pre-filter `resolved`; the port contract itself stays here.
    for name, host, port, topic in resolved:
        port_local = BASE_PORT if not inbounds else EXTRA_PORT + len(inbounds) - 1
        while port_local in used_ports:
            port_local += 1
        used_ports.add(port_local)

        tag = "vpn-%d" % (len(outbounds) + 1)
        out = dict(topic)
        out["tag"] = tag
        outbounds.append(out)
        inbounds.append({
            "type": "socks", "tag": "socks-in-%d" % len(inbounds),
            "listen": "127.0.0.1", "listen_port": port_local,
        })
        rules.append({"inbound": [inbounds[-1]["tag"]], "outbound": tag})
        meta.append({"tag": tag, "port": port_local, "host": host,
                     "remote_port": port, "name": name})

    config = {
        "log": {"level": "error", "timestamp": True},
        "inbounds": inbounds,
        "outbounds": outbounds + [{"type": "direct", "tag": "direct"}],
        "route": {"rules": rules},
        "experimental": {"clash_api": {"external_controller": "127.0.0.1:9090"}},
    }
    with open(args.out, "w", encoding="utf-8") as fh:
        json.dump(config, fh, ensure_ascii=False, indent=1)

    with open(args.out + ".meta.json", "w", encoding="utf-8") as fh:
        json.dump(meta, fh, ensure_ascii=False, indent=1)

    for name, key, why in skipped:
        print("skip %-28s %-30s %s" % (name, key, why), file=sys.stderr)
    print("endpoints: %d (ports %s)" % (
        len(meta), ",".join(str(m["port"]) for m in meta) or "-"))


if __name__ == "__main__":
    main()
