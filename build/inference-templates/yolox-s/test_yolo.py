"""Offline unit tests for the YOLOX-S callable runtime recipe (no torch required)."""

from __future__ import annotations

import base64
import hashlib
import http.client
import io
import json
from pathlib import Path
import sys
import tarfile
import tempfile
import threading
import types
import unittest
from http.server import ThreadingHTTPServer

HERE = Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

import build as yolo_build  # noqa: E402


def _import_yolo_serve_with_stubs():
    """Import yolo_serve without requiring PyTorch or Pillow in unit-test CI."""
    saved = {}
    for mod in ("PIL", "PIL.Image", "yolox_model", "yolo_serve"):
        if mod in sys.modules:
            saved[mod] = sys.modules[mod]

    class FakeImage:
        def __init__(self, raw: bytes):
            if not raw.startswith(b"IMG:"):
                raise ValueError("not an image")
            self.raw = raw

        def load(self):
            return None

    fake_image_mod = types.ModuleType("PIL.Image")
    fake_image_mod.open = lambda bio: FakeImage(bio.read())
    fake_pil = types.ModuleType("PIL")
    fake_pil.Image = fake_image_mod

    fake_model_mod = types.ModuleType("yolox_model")
    fake_model_mod.YOLOXRunner = object

    sys.modules["PIL"] = fake_pil
    sys.modules["PIL.Image"] = fake_image_mod
    sys.modules["yolox_model"] = fake_model_mod
    sys.modules.pop("yolo_serve", None)

    try:
        import yolo_serve  # type: ignore
        return yolo_serve
    finally:
        for mod in ("PIL", "PIL.Image", "yolox_model", "yolo_serve"):
            sys.modules.pop(mod, None)
        sys.modules.update(saved)


class FakeRunner:
    def __init__(self):
        self.variant = "s"
        self.device = "cuda:0"
        self.input_size = 640
        self.num_classes = 3
        self.classes = ["person", "bicycle", "car"]
        self.last_call = None

    def detect(self, image, conf=0.25, iou=0.45, max_det=300, filter_classes=None):
        self.last_call = {
            "raw": image.raw,
            "conf": conf,
            "iou": iou,
            "max_det": max_det,
            "filter_classes": filter_classes,
        }
        return {
            "image": {"width": 640, "height": 480},
            "detections": [
                {"class_id": 0, "class_name": "person", "confidence": 0.91, "bbox": [10.0, 20.0, 100.0, 200.0]}
            ],
            "count": 1,
            "timing_ms": {"preprocess": 1.0, "inference": 2.0, "postprocess": 0.5, "total": 3.5},
        }


class YoloBuildTest(unittest.TestCase):
    def test_build_is_deterministic_and_contains_runtime_files(self):
        first = yolo_build.build_bytes()
        second = yolo_build.build_bytes()
        self.assertEqual(first, second)
        with tarfile.open(fileobj=io.BytesIO(first), mode="r:gz") as tar:
            names = [m.name for m in tar.getmembers()]
        self.assertEqual(names, ["yolo_serve.py", "yolox_model.py"])


class YoloServeTest(unittest.TestCase):
    def setUp(self):
        self.mod = _import_yolo_serve_with_stubs()
        self.service = self.mod.DetectionService("/model", "auto", "", 640, concurrency=2, timeout=5.0)
        self.runner = FakeRunner()
        self.service.runner = self.runner
        self.service.status = "ready"
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), self.mod.make_handler(self.service, 1024 * 1024))
        self.port = self.server.server_address[1]
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()

    def _request_raw(self, method: str, path: str, body: bytes | None = None, headers: dict[str, str] | None = None):
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=5)
        try:
            conn.request(method, path, body=body, headers=headers or {})
            resp = conn.getresponse()
            data = json.loads(resp.read().decode("utf-8"))
            return resp.status, data, resp.getheader("Server") or ""
        finally:
            conn.close()

    def _request(self, method: str, path: str, body: bytes | None = None, headers: dict[str, str] | None = None):
        status, data, _ = self._request_raw(method, path, body=body, headers=headers)
        return status, data

    def test_health_and_classes(self):
        status, body, server_hdr = self._request_raw("GET", "/health")
        self.assertEqual(status, 200)
        self.assertEqual(body["status"], "ok")
        self.assertEqual(body["classes"], 3)
        self.assertEqual(server_hdr.split()[0], "GPUWorksCallable/1")

        # Terminal init failure must report 503 with status="failed" and GPUWorksCallable/1
        # so the agent ends startup early with ErrorCallableInitFailed.
        self.service.status = "failed"
        self.service.error = "missing weights"
        status, body, server_hdr = self._request_raw("GET", "/health")
        self.assertEqual(status, 503)
        self.assertEqual(body["status"], "failed")
        self.assertEqual(body["error"], "missing weights")
        self.assertEqual(server_hdr.split()[0], "GPUWorksCallable/1")
        self.service.status = "ready"
        self.service.error = None

        status, body = self._request("GET", "/classes")
        self.assertEqual(status, 200)
        self.assertEqual(body["count"], 3)
        self.assertEqual(body["classes"][1], {"id": 1, "name": "bicycle"})

    def test_detect_json_and_v1_alias(self):
        payload = json.dumps({
            "model": "yolox-s",
            "image": "data:image/jpeg;base64," + base64.b64encode(b"IMG:ok").decode("ascii"),
            "conf": 0.4,
            "iou": 0.5,
            "classes": "person,2",
        }).encode("utf-8")
        status, body = self._request("POST", "/v1/detect", payload, {"Content-Type": "application/json"})
        self.assertEqual(status, 200)
        self.assertEqual(body["count"], 1)
        self.assertEqual(body["model"], "yolox-s")
        self.assertEqual(self.runner.last_call["conf"], 0.4)
        self.assertEqual(self.runner.last_call["filter_classes"], {0, 2})

    def test_detect_multipart_and_chunked(self):
        boundary = "----TestBoundary"
        mp = (
            f"--{boundary}\r\nContent-Disposition: form-data; name=\"conf\"\r\n\r\n0.35\r\n"
            f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.jpg\"\r\n"
            f"Content-Type: image/jpeg\r\n\r\n"
        ).encode("utf-8") + b"IMG:mp" + f"\r\n--{boundary}--\r\n".encode("utf-8")

        status, body = self._request(
            "POST",
            "/detect",
            mp,
            {"Content-Type": f"multipart/form-data; boundary={boundary}"},
        )
        self.assertEqual(status, 200)
        self.assertEqual(body["count"], 1)
        self.assertEqual(self.runner.last_call["raw"], b"IMG:mp")
        self.assertEqual(self.runner.last_call["conf"], 0.35)

        # Verify chunked transfer encoding
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=5)
        try:
            conn.putrequest("POST", "/detect")
            conn.putheader("Content-Type", f"multipart/form-data; boundary={boundary}")
            conn.putheader("Transfer-Encoding", "chunked")
            conn.endheaders()
            mid = len(mp) // 2
            for part in (mp[:mid], mp[mid:]):
                conn.send(f"{len(part):x}\r\n".encode("ascii") + part + b"\r\n")
            conn.send(b"0\r\n\r\n")
            resp = conn.getresponse()
            data = json.loads(resp.read().decode("utf-8"))
            self.assertEqual(resp.status, 200)
            self.assertEqual(data["count"], 1)
        finally:
            conn.close()

    def test_rejects_invalid_inputs_and_not_ready(self):
        status, body = self._request("POST", "/detect", b"{}", {"Content-Type": "application/json"})
        self.assertEqual(status, 400)
        self.assertEqual(body["error"]["code"], "missing_image")

        bad = json.dumps({"image": base64.b64encode(b"IMG:ok").decode(), "conf": 2.0}).encode()
        status, body = self._request("POST", "/detect", bad, {"Content-Type": "application/json"})
        self.assertEqual(status, 400)
        self.assertEqual(body["error"]["code"], "invalid_parameter")

        # Booleans must be rejected for numeric/class parameters.
        bool_cls = json.dumps({"image": base64.b64encode(b"IMG:ok").decode(), "classes": [True]}).encode()
        status, body = self._request("POST", "/detect", bool_cls, {"Content-Type": "application/json"})
        self.assertEqual(status, 400)
        self.assertEqual(body["error"]["code"], "invalid_parameter")

        self.service.status = "starting"
        status, _ = self._request("GET", "/health")
        self.assertEqual(status, 503)

    def test_malformed_framing_and_oversized_body_close_connection(self):
        # Negative chunk size must return 400 and close connection.
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=5)
        try:
            conn.putrequest("POST", "/detect")
            conn.putheader("Content-Type", "application/json")
            conn.putheader("Transfer-Encoding", "chunked")
            conn.endheaders()
            conn.send(b"-1\r\nhello\r\n0\r\n\r\n")
            resp = conn.getresponse()
            body = json.loads(resp.read().decode("utf-8"))
            self.assertEqual(resp.status, 400)
            self.assertEqual(body["error"]["code"], "invalid_request")
            self.assertEqual((resp.getheader("Connection") or "").lower(), "close")
        finally:
            conn.close()

        # Negative Content-Length returns 400 and closes connection.
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=5)
        try:
            conn.putrequest("POST", "/detect")
            conn.putheader("Content-Type", "application/json")
            conn.putheader("Content-Length", "-5")
            conn.endheaders()
            resp = conn.getresponse()
            body = json.loads(resp.read().decode("utf-8"))
            self.assertEqual(resp.status, 400)
            self.assertEqual(body["error"]["code"], "invalid_request")
            self.assertEqual((resp.getheader("Connection") or "").lower(), "close")
        finally:
            conn.close()

        # Oversized Content-Length returns 413 and closes connection to prevent keep-alive desync.
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=5)
        try:
            conn.putrequest("POST", "/detect")
            conn.putheader("Content-Type", "application/json")
            conn.putheader("Content-Length", str(2 * 1024 * 1024))
            conn.endheaders()
            resp = conn.getresponse()
            body = json.loads(resp.read().decode("utf-8"))
            self.assertEqual(resp.status, 413)
            self.assertEqual(body["error"]["code"], "request_too_large")
            self.assertEqual((resp.getheader("Connection") or "").lower(), "close")
        finally:
            conn.close()


class YoloModelLoaderTest(unittest.TestCase):
    def _import_yolox_model_with_stubs(self, fake_load):
        saved = {}
        for mod in ("numpy", "torch", "torch.nn", "PIL", "PIL.Image", "yolox_model"):
            if mod in sys.modules:
                saved[mod] = sys.modules[mod]

        class FakeTensor:
            pass

        class FakeModule:
            pass

        fake_np = types.ModuleType("numpy")
        fake_np.ndarray = object
        fake_torch = types.ModuleType("torch")
        fake_torch.Tensor = FakeTensor
        fake_torch.device = object
        fake_torch.load = fake_load
        fake_nn = types.ModuleType("torch.nn")
        fake_nn.Module = FakeModule
        fake_torch.nn = fake_nn
        fake_pil = types.ModuleType("PIL")
        fake_image = types.ModuleType("PIL.Image")
        fake_pil.Image = fake_image

        sys.modules["numpy"] = fake_np
        sys.modules["torch"] = fake_torch
        sys.modules["torch.nn"] = fake_nn
        sys.modules["PIL"] = fake_pil
        sys.modules["PIL.Image"] = fake_image
        sys.modules.pop("yolox_model", None)

        try:
            import yolox_model  # type: ignore
            return yolox_model, FakeTensor
        finally:
            for mod in ("numpy", "torch", "torch.nn", "PIL", "PIL.Image", "yolox_model"):
                sys.modules.pop(mod, None)
            sys.modules.update(saved)

    def test_load_state_dict_refuses_unpinned_unsafe_fallback_and_allows_pinned(self):
        calls: list[dict] = []
        tensor_cls_holder: list[type] = []

        def fake_load(path, map_location="cpu", **kwargs):
            calls.append({"path": path, **kwargs})
            if kwargs.get("weights_only", False):
                raise RuntimeError("legacy format rejected by weights_only=True")
            return {"state_dict": {"module.w": tensor_cls_holder[0]()}}

        mod, fake_tensor_cls = self._import_yolox_model_with_stubs(fake_load)
        tensor_cls_holder.append(fake_tensor_cls)

        with tempfile.TemporaryDirectory() as td:
            pt = Path(td) / "pytorch_model.pt"
            pt.write_bytes(b"untrusted-legacy-bytes")
            with self.assertRaises(RuntimeError) as ctx:
                mod._load_state_dict(Path(td))
            self.assertIn("refusing unsafe pickle fallback", str(ctx.exception))
            self.assertEqual(len(calls), 1)
            self.assertTrue(calls[0]["weights_only"])

            # Pinning the file's digest allows the legacy weights_only=False fallback.
            calls.clear()
            digest = hashlib.sha256(b"untrusted-legacy-bytes").hexdigest()
            orig = mod._PINNED_LEGACY_CHECKPOINT_SHA256
            mod._PINNED_LEGACY_CHECKPOINT_SHA256 = frozenset({digest})
            try:
                state, name = mod._load_state_dict(Path(td))
            finally:
                mod._PINNED_LEGACY_CHECKPOINT_SHA256 = orig
            self.assertEqual(name, "pytorch_model.pt")
            self.assertIn("w", state)
            self.assertEqual(len(calls), 2)
            self.assertTrue(calls[0]["weights_only"])
            self.assertFalse(calls[1]["weights_only"])


if __name__ == "__main__":
    unittest.main()
