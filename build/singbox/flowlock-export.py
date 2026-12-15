#!/usr/bin/env python3
"""Convert a FlowLock state.json into the sing-box "source" document.

FlowLock keeps every subscription server as an Xray outbound; sing-box cannot
consume Xray inline outbounds, so this rewrites them into sing-box vless
outbounds. The result is the *source* the config generator resolves endpoint
keys ("vless|host|port") against, and nothing else.

Usage: flowlock-export.py <FlowLock state.json> <source.json>
"""
import json
import sys


def convert(srv):
    xray = srv.get("xray") or {}
    if (xray.get("protocol") or "").lower() != "vless":
        return None
    stream = xray.get("streamSettings") or {}
    net = stream.get("network") or "tcp"
    if net not in ("tcp", "ws", "grpc", "httpupgrade"):
        return None  # xhttp and friends have no sing-box equivalent
    security = stream.get("security") or "none"
    first = ((xray.get("settings") or {}).get("vnext") or [{}])[0]
    user = (first.get("users") or [{}])[0]

    out = {
        "type": "vless",
        "tag": "%s:%s" % (srv["host"], srv["port"]),
        "server": srv["host"],
        "server_port": int(srv["port"]),
        "uuid": user.get("id"),
        "flow": user.get("flow") or "",
    }
    if security == "reality":
        reality = stream.get("realitySettings") or {}
        out["tls"] = {
            "enabled": True,
            "server_name": reality.get("serverName"),
            "utls": {"enabled": True, "fingerprint": reality.get("fingerprint") or "chrome"},
            "reality": {
                "enabled": True,
                "public_key": reality.get("publicKey"),
                "short_id": reality.get("shortId") or "",
            },
        }
        out["flow"] = out["flow"] or "xtls-rprx-vision"
    elif security == "tls":
        tls = stream.get("tlsSettings") or {}
        out["tls"] = {
            "enabled": True,
            "server_name": tls.get("serverName") or srv["host"],
            "utls": {"enabled": True, "fingerprint": "chrome"},
        }
    if net == "ws":
        ws = stream.get("wsSettings") or {}
        out["transport"] = {"type": "ws", "path": ws.get("path") or "/",
                            "headers": ws.get("headers") or {}}
    elif net == "grpc":
        grpc = stream.get("grpcSettings") or {}
        out["transport"] = {"type": "grpc", "service_name": grpc.get("serviceName") or ""}
    elif net == "httpupgrade":
        hu = stream.get("httpupgradeSettings") or {}
        out["transport"] = {"type": "httpupgrade", "path": hu.get("path") or "/"}
    return out


def main():
    state_path, out_path = sys.argv[1], sys.argv[2]
    with open(state_path, encoding="utf-8") as fh:
        state = json.load(fh)

    outbounds, seen = [], set()
    for sub in state.get("subscriptions", []):
        for srv in sub.get("servers", []):
            pair = (srv.get("host"), srv.get("port"))
            if pair in seen:
                continue
            out = convert(srv)
            if not out:
                continue
            seen.add(pair)
            outbounds.append(out)

    with open(out_path, "w", encoding="utf-8") as fh:
        json.dump({"outbounds": outbounds}, fh, ensure_ascii=False, indent=1)
    print("converted: %d outbounds" % len(outbounds))


if __name__ == "__main__":
    main()
