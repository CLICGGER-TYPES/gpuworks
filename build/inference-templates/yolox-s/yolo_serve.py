#!/usr/bin/env python3
"""Stdlib HTTP server for GPUWorks callable YOLOX object detection templates."""

from __future__ import annotations

import argparse
import base64
import io
import json
import signal
import threading
import time
import traceback
import uuid
from concurrent.futures import ThreadPoolExecutor, TimeoutError
from email.parser import BytesParser
from email.policy import default as email_policy
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any

from PIL import Image

from yolox_model import YOLOXRunner


class ServiceError(Exception):
    def __init__(self, status: int, code: str, message: str, close_connection: bool = False):
        super().__init__(message)
        self.status = status
        self.code = code
        self.message = message
        self.close_connection = close_connection


class DetectionService:
    def __init__(self, model_path: str, device: str, variant: str, input_size: int, concurrency: int, timeout: float):
        self.model_path = model_path
        self.device_req = device
        self.variant_req = variant
        self.input_size = input_size
        self.timeout = timeout
        self.status = "starting"
        self.error = ""
        self.runner: YOLOXRunner | None = None
        self.lock = threading.Lock()
        self.infer_lock = threading.Lock()
        self.slots = threading.BoundedSemaphore(concurrency)
        self.executor = ThreadPoolExecutor(max_workers=concurrency, thread_name_prefix="gpuworks-yolo")

    def load(self) -> None:
        try:
            runner = YOLOXRunner(
                model_path=self.model_path,
                device=self.device_req,
                variant=self.variant_req,
                input_size=self.input_size,
            )
            with self.lock:
                self.runner = runner
                self.status = "ready"
            print(
                f"[gpuworks-yolo] ready: variant=yolox-{runner.variant} device={runner.device} "
                f"preproc={runner.preproc['source_format']} classes={runner.num_classes}",
                flush=True,
            )
        except Exception as exc:
            with self.lock:
                self.status = "failed"
                self.error = f"{type(exc).__name__}: {exc}"
            traceback.print_exc()

    def health(self) -> tuple[int, dict[str, Any]]:
        with self.lock:
            status = self.status
            error = self.error
            runner = self.runner
        if status == "ready" and runner is not None:
            return 200, {
                "status": "ok",
                "model": f"yolox-{runner.variant}",
                "device": str(runner.device),
                "input_size": runner.input_size,
                "classes": runner.num_classes,
            }
        return 503, {"status": status, "error": error or "loading"}

    def classes(self) -> tuple[int, dict[str, Any]]:
        with self.lock:
            runner = self.runner
            status = self.status
        if status != "ready" or runner is None:
            raise ServiceError(503, "service_not_ready", "model is not ready")
        return 200, {
            "model": f"yolox-{runner.variant}",
            "count": len(runner.classes),
            "classes": [{"id": idx, "name": name} for idx, name in enumerate(runner.classes)],
        }

    def detect(self, image_bytes: bytes, params: dict[str, Any]) -> dict[str, Any]:
        with self.lock:
            runner = self.runner
            status = self.status
            error = self.error
        if status != "ready" or runner is None:
            raise ServiceError(503, "service_not_ready", error or status)

        conf = _parse_float(params.get("conf", params.get("confidence", 0.25)), "conf", 0.0, 1.0)
        iou = _parse_float(params.get("iou", params.get("iou_threshold", 0.45)), "iou", 0.0, 1.0)
        max_det = _parse_int(params.get("max_det", 300), "max_det", 1, 1000)
        filter_classes = _parse_classes(params.get("classes"), runner.classes)

        if not self.slots.acquire(blocking=False):
            raise ServiceError(429, "concurrency_limit", "all inference slots are busy")

        def run() -> dict[str, Any]:
            try:
                try:
                    image = Image.open(io.BytesIO(image_bytes))
                    image.load()
                except Exception as exc:
                    raise ServiceError(400, "invalid_image", f"failed to decode image: {exc}") from exc
                with self.infer_lock:
                    res = runner.detect(image, conf=conf, iou=iou, max_det=max_det, filter_classes=filter_classes)
                return {
                    "id": f"det-{uuid.uuid4().hex[:16]}",
                    "object": "vision.detection",
                    "created": int(time.time()),
                    "model": str(params.get("model") or f"yolox-{runner.variant}"),
                    "device": str(runner.device),
                    **res,
                }
            finally:
                self.slots.release()

        try:
            fut = self.executor.submit(run)
        except Exception:
            self.slots.release()
            raise
        try:
            return fut.result(timeout=self.timeout)
        except TimeoutError as exc:
            raise ServiceError(504, "call_timeout", f"inference exceeded {self.timeout:g}s") from exc


def _parse_float(val: Any, name: str, lo: float, hi: float) -> float:
    if isinstance(val, bool):
        raise ServiceError(400, "invalid_parameter", f"{name} must be a number")
    try:
        f = float(val)
    except Exception as exc:
        raise ServiceError(400, "invalid_parameter", f"{name} must be a number") from exc
    if not (lo <= f <= hi):
        raise ServiceError(400, "invalid_parameter", f"{name} must be between {lo} and {hi}")
    return f


def _parse_int(val: Any, name: str, lo: int, hi: int) -> int:
    if isinstance(val, bool):
        raise ServiceError(400, "invalid_parameter", f"{name} must be an integer")
    if isinstance(val, int):
        i = val
    elif isinstance(val, str):
        try:
            i = int(val.strip())
        except Exception as exc:
            raise ServiceError(400, "invalid_parameter", f"{name} must be an integer") from exc
    else:
        raise ServiceError(400, "invalid_parameter", f"{name} must be an integer")
    if not (lo <= i <= hi):
        raise ServiceError(400, "invalid_parameter", f"{name} must be between {lo} and {hi}")
    return i


def _parse_classes(raw: Any, class_names: list[str]) -> set[int] | None:
    if raw is None or raw == "":
        return None
    if isinstance(raw, str):
        items = [x.strip() for x in raw.split(",") if x.strip()]
    elif isinstance(raw, list):
        items = raw
    else:
        raise ServiceError(400, "invalid_parameter", "classes must be a list or comma-separated string")
    if not items:
        return None
    name_to_id = {name.lower(): idx for idx, name in enumerate(class_names)}
    out: set[int] = set()
    for item in items:
        if isinstance(item, bool):
            raise ServiceError(400, "invalid_parameter", f"unknown class filter: {item!r}")
        if isinstance(item, int) or (isinstance(item, str) and item.isdigit()):
            cid = int(item)
            if 0 <= cid < len(class_names):
                out.add(cid)
                continue
        key = str(item).strip().lower()
        if key in name_to_id:
            out.add(name_to_id[key])
            continue
        raise ServiceError(400, "invalid_parameter", f"unknown class filter: {item!r}")
    return out


def _decode_base64_image(raw: str) -> bytes:
    text = raw.strip()
    if text.startswith("data:") and "," in text:
        text = text.split(",", 1)[1]
    try:
        return base64.b64decode(text, validate=False)
    except Exception as exc:
        raise ServiceError(400, "invalid_image", f"invalid base64 image: {exc}") from exc


def _parse_multipart(content_type: str, body: bytes) -> tuple[dict[str, Any], bytes]:
    raw_msg = f"Content-Type: {content_type}\r\nMIME-Version: 1.0\r\n\r\n".encode("utf-8") + body
    msg = BytesParser(policy=email_policy).parsebytes(raw_msg)
    if not msg.is_multipart():
        raise ServiceError(400, "invalid_request", "malformed multipart/form-data body")
    params: dict[str, Any] = {}
    image_bytes: bytes | None = None
    for part in msg.iter_parts():
        name = part.get_param("name", header="content-disposition")
        if not name:
            continue
        filename = part.get_filename()
        payload = part.get_payload(decode=True) or b""
        if filename is not None or name in ("file", "image"):
            if image_bytes is None and payload:
                image_bytes = payload
        else:
            params[name] = payload.decode("utf-8", errors="replace").strip()
    if not image_bytes:
        raise ServiceError(400, "missing_image", "multipart form requires a 'file' or 'image' field")
    return params, image_bytes


def make_handler(service: DetectionService, max_body_bytes: int):
    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"
        server_version = "GPUWorksCallable/1"

        def log_message(self, fmt: str, *args: Any) -> None:
            # Keep stdout quiet for /health probes; log errors and detections
            if args and isinstance(args[0], str) and args[0].startswith("GET /health"):
                return
            super().log_message(fmt, *args)

        def _send_json(self, status: int, body: dict[str, Any], close: bool = False) -> None:
            raw = json.dumps(body, ensure_ascii=False).encode("utf-8")
            self.send_response(status)
            self.send_header("Content-Type", "application/json; charset=utf-8")
            self.send_header("Content-Length", str(len(raw)))
            if close:
                self.close_connection = True
                self.send_header("Connection", "close")
            self.end_headers()
            self.wfile.write(raw)

        def _read_exact(self, n: int) -> bytes:
            data = self.rfile.read(n)
            if len(data) != n:
                raise ServiceError(400, "incomplete_body", "unexpected EOF while reading request body", close_connection=True)
            return data

        def _read_line(self, max_len: int = 4096) -> bytes:
            line = self.rfile.readline(max_len + 1)
            if not line or len(line) > max_len or not line.endswith(b"\n"):
                raise ServiceError(400, "invalid_request", "malformed chunked framing", close_connection=True)
            return line

        def _read_body(self) -> bytes:
            te = (self.headers.get("Transfer-Encoding") or "").lower()
            if "chunked" in te:
                chunks: list[bytes] = []
                total = 0
                while True:
                    line = self._read_line()
                    size_str = line.split(b";", 1)[0].strip()
                    if not size_str or any(c not in b"0123456789abcdefABCDEF" for c in size_str):
                        raise ServiceError(400, "invalid_request", "invalid chunk size", close_connection=True)
                    chunk_len = int(size_str, 16)
                    if chunk_len == 0:
                        while True:
                            trailer = self._read_line()
                            if trailer in (b"\r\n", b"\n"):
                                break
                        break
                    total += chunk_len
                    if total > max_body_bytes:
                        raise ServiceError(413, "request_too_large", f"body exceeds {max_body_bytes} bytes", close_connection=True)
                    chunks.append(self._read_exact(chunk_len))
                    crlf = self._read_line(4)
                    if crlf not in (b"\r\n", b"\n"):
                        raise ServiceError(400, "invalid_request", "missing chunk terminator", close_connection=True)
                return b"".join(chunks)
            raw_len = self.headers.get("Content-Length")
            if raw_len is None:
                raise ServiceError(411, "length_required", "Content-Length header is required", close_connection=True)
            try:
                length = int(raw_len.strip())
            except ValueError as exc:
                raise ServiceError(400, "invalid_request", "invalid Content-Length header", close_connection=True) from exc
            if length < 0:
                raise ServiceError(400, "invalid_request", "negative Content-Length header", close_connection=True)
            if length > max_body_bytes:
                raise ServiceError(413, "request_too_large", f"body exceeds {max_body_bytes} bytes", close_connection=True)
            return self._read_exact(length) if length > 0 else b""

        def do_GET(self) -> None:
            path = self.path.split("?", 1)[0]
            try:
                if path in ("/health", "/healthz"):
                    status, body = service.health()
                    self._send_json(status, body)
                elif path in ("/classes", "/v1/classes"):
                    status, body = service.classes()
                    self._send_json(status, body)
                else:
                    self._send_json(404, {"error": {"code": "not_found", "message": f"unknown route {path}"}})
            except ServiceError as exc:
                self._send_json(exc.status, {"error": {"code": exc.code, "message": exc.message}})
            except Exception as exc:
                traceback.print_exc()
                self._send_json(500, {"error": {"code": "internal_error", "message": str(exc)}})

        def do_POST(self) -> None:
            path = self.path.split("?", 1)[0]
            try:
                if path not in ("/detect", "/v1/detect"):
                    self._send_json(404, {"error": {"code": "not_found", "message": f"unknown route {path}"}}, close=True)
                    return
                body = self._read_body()
                ctype = (self.headers.get("Content-Type") or "").strip()
                if ctype.lower().startswith("multipart/form-data"):
                    params, image_bytes = _parse_multipart(ctype, body)
                elif ctype.lower().startswith("application/json") or not ctype:
                    try:
                        params = json.loads(body.decode("utf-8"))
                    except Exception as exc:
                        raise ServiceError(400, "invalid_json", f"invalid JSON body: {exc}") from exc
                    if not isinstance(params, dict):
                        raise ServiceError(400, "invalid_json", "JSON body must be an object")
                    img_b64 = params.get("image") or params.get("image_base64")
                    if not isinstance(img_b64, str) or not img_b64.strip():
                        raise ServiceError(400, "missing_image", "JSON body requires 'image' (base64 or data URL)")
                    image_bytes = _decode_base64_image(img_b64)
                else:
                    raise ServiceError(415, "unsupported_media_type", f"unsupported Content-Type: {ctype}")

                result = service.detect(image_bytes, params)
                self._send_json(200, result)
            except ServiceError as exc:
                self._send_json(exc.status, {"error": {"code": exc.code, "message": exc.message}}, close=exc.close_connection)
            except Exception as exc:
                traceback.print_exc()
                self._send_json(500, {"error": {"code": "internal_error", "message": str(exc)}}, close=True)

    return Handler


def main() -> None:
    parser = argparse.ArgumentParser(description="GPUWorks callable YOLOX detection service")
    parser.add_argument("--model", required=True, help="Path to YOLOX weights directory")
    parser.add_argument("--host", default="0.0.0.0")
    parser.add_argument("--port", type=int, required=True)
    parser.add_argument("--device", default="auto", choices=["auto", "cuda", "npu", "cpu"])
    parser.add_argument("--variant", default="", help="Optional YOLOX variant override (tiny/s/m/l/x)")
    parser.add_argument("--input-size", type=int, default=640)
    parser.add_argument("--max-concurrency", type=int, default=8)
    parser.add_argument("--request-timeout", type=float, default=60.0)
    parser.add_argument("--max-body-bytes", type=int, default=32 * 1024 * 1024)
    args = parser.parse_args()

    service = DetectionService(
        model_path=args.model,
        device=args.device,
        variant=args.variant,
        input_size=args.input_size,
        concurrency=args.max_concurrency,
        timeout=args.request_timeout,
    )
    threading.Thread(target=service.load, name="yolox-loader", daemon=True).start()

    server = ThreadingHTTPServer((args.host, args.port), make_handler(service, args.max_body_bytes))
    server.daemon_threads = True

    def shutdown(_signum: int, _frame: Any) -> None:
        threading.Thread(target=server.shutdown, daemon=True).start()

    signal.signal(signal.SIGTERM, shutdown)
    signal.signal(signal.SIGINT, shutdown)
    print(f"[gpuworks-yolo] listening on {args.host}:{args.port} (model={args.model}, device={args.device})", flush=True)
    try:
        server.serve_forever()
    finally:
        server.server_close()
        service.executor.shutdown(wait=False)


if __name__ == "__main__":
    main()
