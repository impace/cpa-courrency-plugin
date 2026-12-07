#!/usr/bin/env python3
"""Exercise a built native library's JSON ABI without CPA or provider traffic.

Usage: python3 scripts/verify-local-abi.py /absolute/path/to/plugin.so
This checks ABI-level callback handoff; it is not a live CPA integration test.
"""

import base64
import ctypes
import json
from pathlib import Path
import sys
import time


class Buffer(ctypes.Structure):
    _fields_ = [("ptr", ctypes.c_void_p), ("len", ctypes.c_size_t)]


Call = ctypes.CFUNCTYPE(
    ctypes.c_int,
    ctypes.c_char_p,
    ctypes.POINTER(ctypes.c_uint8),
    ctypes.c_size_t,
    ctypes.POINTER(Buffer),
)
Free = ctypes.CFUNCTYPE(None, ctypes.c_void_p, ctypes.c_size_t)
Shutdown = ctypes.CFUNCTYPE(None)


class PluginAPI(ctypes.Structure):
    _fields_ = [
        ("abi_version", ctypes.c_uint32),
        ("call", Call),
        ("free_buffer", Free),
        ("shutdown", Shutdown),
    ]


HEADER = "X-Cpa-Concurrency-Request-Id"


def verify(library_path):
    library = ctypes.CDLL(str(Path(library_path).resolve(strict=True)))
    initialize = library.cliproxy_plugin_init
    initialize.argtypes = [ctypes.c_void_p, ctypes.POINTER(PluginAPI)]
    initialize.restype = ctypes.c_int
    api = PluginAPI()
    assert initialize(None, ctypes.byref(api)) == 0
    assert api.abi_version > 0

    def call(method, request, *, error_code=None):
        payload = json.dumps(request).encode("utf-8")
        data = (ctypes.c_uint8 * len(payload)).from_buffer_copy(payload)
        response = Buffer()
        status = api.call(method.encode("ascii"), data, len(data), ctypes.byref(response))
        try:
            envelope = json.loads(ctypes.string_at(response.ptr, response.len))
        finally:
            api.free_buffer(response.ptr, response.len)
        if error_code is not None:
            assert status != 0 and not envelope["ok"], envelope
            assert envelope["error"]["code"] == error_code, envelope
            return envelope
        assert status == 0 and envelope["ok"], envelope
        return envelope["result"]

    def before(request_id):
        response = call(
            "request.intercept_before",
            {"RequestID": request_id, "Headers": {HEADER: ["forged-client-value"]}},
        )
        assert not response["Terminate"], response
        assert response["Headers"][HEADER] == [request_id], response
        return response["Headers"]

    def pick(headers, candidates, *, error_code=None):
        return call(
            "scheduler.pick",
            {"Options": {"Headers": headers}, "Candidates": [{"ID": x} for x in candidates]},
            error_code=error_code,
        )

    def after(request_id, headers, auth_id):
        response = call(
            "request.intercept_after",
            {"RequestID": request_id, "Headers": headers, "Metadata": {"selected_auth_id": auth_id}},
        )
        if not response["Terminate"]:
            assert HEADER in response["ClearHeaders"], response
            assert HEADER not in (response["Headers"] or {}), response
        return response

    def finish(request_id):
        call("request.complete", {"RequestID": request_id, "Outcome": "canceled"})

    try:
        config = b"authority: local\naccount_limits: {a: 1, b: 1}\nwarm_reserved_slots: 0\nwait_timeout: 2ms\n"
        registration = call("plugin.register", {"schema_version": 4, "config_yaml": base64.b64encode(config).decode("ascii")})
        assert registration["capabilities"]["scheduler_across_priorities"] is True, registration

        def runtime_config(path):
            response = call("management.handle", {"Method": "GET", "Path": path})
            assert response["StatusCode"] == 200, response
            return json.loads(base64.b64decode(response["Body"]))

        registered_path = "/plugins/cpa-account-concurrency-impace/runtime-config"
        host_path = "/v0/management" + registered_path
        for path in (registered_path, host_path):
            live = runtime_config(path)
            assert live["plugin_id"] == "cpa-account-concurrency-impace", live
            assert live["ready"] and live["account_limits"] == {"a": 1, "b": 1}, live
        for value in ("1.9", "1.0"):
            invalid = f"account_limits: {{a: {value}}}\n".encode("ascii")
            rejected = call("plugin.reconfigure", {"schema_version": 4, "config_yaml": base64.b64encode(invalid).decode("ascii")}, error_code="plugin_error")
            assert "must be an integer" in rejected["error"]["message"], rejected
            assert runtime_config(host_path)["account_limits"] == {"a": 1, "b": 1}
        print("PASS: native ABI full management path and invalid limits preserve live policy")

        first = before("abi-first")
        second = before("abi-second")
        assert pick(first, ["a", "b"])["AuthID"] == "a"
        assert pick(second, ["a", "b"])["AuthID"] == "b"
        assert not after("abi-second", second, "b")["Terminate"]
        assert not after("abi-first", first, "a")["Terminate"]
        third = before("abi-third")
        pick(third, ["a", "b"], error_code="account_concurrency_limit")
        finish("abi-first")
        assert pick(third, ["a"])["AuthID"] == "a"
        finish("abi-third")
        assert after("abi-third", third, "a")["Terminate"]
        finish("abi-second")
        print("PASS: native ABI selection, exact request handoff, capacity and cancellation")

        retry = before("abi-retry")
        pick(retry, ["a"])
        assert not after("abi-retry", retry, "a")["Terminate"]
        pick(retry, ["a"])
        assert not after("abi-retry", retry, "a")["Terminate"]
        finish("abi-retry")
        print("PASS: native ABI same-account retry")

        abandoned = before("abi-abandoned")
        pick(abandoned, ["a"])
        # No callbacks during the real five-second TTL: only the worker can free it.
        time.sleep(5.6)
        replacement = before("abi-replacement")
        assert pick(replacement, ["a"])["AuthID"] == "a"
        assert after("abi-abandoned", abandoned, "a")["Terminate"]
        finish("abi-abandoned")
        finish("abi-replacement")
        print("PASS: native ABI idle background expiry and no reservation theft")

        running = []
        for index, policy in enumerate((
            b"account_limits: {}\n",
            b"account_limits: {other: 1}\n",
            b"enabled: false\naccount_limits: {unused: 1}\n",
            b"enabled: false\naccount_limits: {}\n",
        )):
            auth_id = f"policy-account-{index}"
            request_id = f"abi-policy-holder-{index}"
            limits = f"account_limits: {{{auth_id}: 1}}\nwarm_reserved_slots: 0\nwait_timeout: 2ms\n".encode("ascii")
            call("plugin.reconfigure", {"schema_version": 4, "config_yaml": base64.b64encode(limits).decode("ascii")})
            headers = before(request_id)
            assert pick(headers, [auth_id])["AuthID"] == auth_id
            call("plugin.reconfigure", {"schema_version": 4, "config_yaml": base64.b64encode(policy).decode("ascii")})
            assert not after(request_id, headers, auth_id)["Terminate"]
            running.append((request_id, headers, auth_id))
        limits = "account_limits: {" + ", ".join(f"{auth_id}: 1" for _, _, auth_id in running) + "}\nwarm_reserved_slots: 0\nwait_timeout: 2ms\n"
        call("plugin.reconfigure", {"schema_version": 4, "config_yaml": base64.b64encode(limits.encode("ascii")).decode("ascii")})
        # Real TTL with no callbacks: handed-off reservations must remain active.
        time.sleep(5.6)
        for request_id, headers, auth_id in running:
            assert not after(request_id, headers, auth_id)["Terminate"]
            overflow = request_id + "-overflow"
            blocked = before(overflow)
            pick(blocked, [auth_id], error_code="account_concurrency_limit")
            finish(request_id)
            finish(request_id)
            assert pick(blocked, [auth_id])["AuthID"] == auth_id
            assert not after(overflow, blocked, auth_id)["Terminate"]
            finish(overflow)
        print("PASS: native ABI policy removal/disable handoff survives real TTL and releases only on completion")

        config = (
            b"authority: local\nmax_concurrency: 2\nwarm_reserved_slots: 0\nwait_timeout: 2ms\n"
            b"account_limits: {small: 1, large: 3, small-fallback: 1, large-fallback: 3}\n"
        )
        call("plugin.register", {"schema_version": 4, "config_yaml": base64.b64encode(config).decode("ascii")})
        for auth_id, limit in (("small", 1), ("large", 3)):
            requests = []
            for i in range(limit):
                request_id = f"abi-limit-{auth_id}-{i}"
                headers = before(request_id)
                assert pick(headers, [auth_id])["AuthID"] == auth_id
                assert not after(request_id, headers, auth_id)["Terminate"]
                requests.append(request_id)
            overflow = f"abi-limit-{auth_id}-overflow"
            pick(before(overflow), [auth_id], error_code="account_concurrency_limit")
            for request_id in [*requests, overflow]:
                finish(request_id)
        print("PASS: native ABI configured per-account scheduler limits")

        for auth_id, limit in (("small-fallback", 1), ("large-fallback", 3)):
            requests = []
            for i in range(limit + 1):
                request_id = f"abi-direct-{auth_id}-{i}"
                response = after(request_id, before(request_id), auth_id)
                assert response["Terminate"] == (i == limit), response
                requests.append(request_id)
            for request_id in requests:
                finish(request_id)
        print("PASS: native ABI per-account post-auth limits without scheduler reservations")
        for i in range(12):
            request_id = f"abi-unlisted-{i}"
            headers = before(request_id)
            assert not pick(headers, ["unlisted"])["Handled"]
            assert not after(request_id, headers, "unlisted")["Terminate"]
            finish(request_id)
        call("plugin.register", {"schema_version": 4, "config_yaml": base64.b64encode(b"account_limits: {}\n").decode("ascii")})
        assert not pick({}, ["unlisted"])["Handled"]
        assert not after("abi-empty", {}, "unlisted")["Terminate"]
        print("PASS: native ABI unlisted accounts and empty policy bypass limits")
        config = b"account_limits: {a: 1, b: 1, c: 1, d: 1, e: 1}\nwait_timeout: 20ms\n"
        call("plugin.reconfigure", {"schema_version": 4, "config_yaml": base64.b64encode(config).decode("ascii")})
        candidates = [{"ID": account, "Priority": 9 if account in "abc" else 7} for account in "abcde"]
        selected = []
        for index in range(5):
            request_id = f"abi-tier-{index}"
            headers = before(request_id)
            result = call("scheduler.pick", {"Options": {"Headers": headers}, "Candidates": candidates})
            selected.append(result["AuthID"])
            assert not after(request_id, headers, result["AuthID"])["Terminate"]
        assert set(selected[:3]) == set("abc") and set(selected[3:]) == set("de"), selected
        overflow = before("abi-tier-full")
        call("scheduler.pick", {"Options": {"Headers": overflow}, "Candidates": candidates}, error_code="account_concurrency_limit")
        finish("abi-tier-0")
        recovered = before("abi-tier-recovered")
        result = call("scheduler.pick", {"Options": {"Headers": recovered}, "Candidates": candidates})
        assert result["AuthID"] == selected[0], result
        for request_id in [*(f"abi-tier-{index}" for index in range(5)), "abi-tier-full", "abi-tier-recovered"]:
            finish(request_id)
        print("PASS: native ABI cross-priority capability, 9-to-7 failover, bounded rejection and return to 9")
        call("plugin.quiesce", {})
    finally:
        api.shutdown()


if __name__ == "__main__":
    if len(sys.argv) != 2:
        raise SystemExit(__doc__)
    verify(sys.argv[1])
