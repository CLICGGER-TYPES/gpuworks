"""Bound inference work and request bytes for the lifetime of each HTTP response."""

import asyncio
from contextlib import AsyncExitStack, asynccontextmanager
import json

from starlette.requests import ClientDisconnect, Request
from starlette.responses import JSONResponse


class AdmissionError(Exception):
    def __init__(self, status, message):
        super().__init__(message)
        self.status = status


def validate_body(body):
    if not isinstance(body, dict):
        raise AdmissionError(400, 'Expected a JSON object')
    messages = body.get('messages')
    if messages is None:
        messages = []
    if not isinstance(messages, list):
        raise AdmissionError(400, 'messages must be an array')
    ids = body.get('input_ids')
    n = body.get('n')
    if ((n is not None and (type(n) is not int or n != 1)) or isinstance(body.get('prompt'), list)
            or isinstance(body.get('text'), list)
            or (isinstance(ids, list) and ids and isinstance(ids[0], list))):
        raise AdmissionError(400, 'Send one prompt and request one completion per call')
    params = body.get('sampling_params')
    if params is None:
        params = {}
    if not isinstance(params, dict):
        raise AdmissionError(400, 'sampling_params must be an object')
    for limit in (body.get('max_tokens'), body.get('max_completion_tokens'), params.get('max_new_tokens')):
        if limit is not None and (type(limit) is not int or limit < 1):
            raise AdmissionError(400, 'Output token limit must be a positive integer')
    return any(isinstance(part, dict) and part.get('type') == 'image_url'
               for message in messages if isinstance(message, dict) and isinstance(message.get('content'), list)
               for part in message['content'])


class RequestAdmission:
    def __init__(self, app, *, max_body_bytes, max_inflight, max_queue, wait_timeout):
        self.app = app
        self.max_body_bytes = max_body_bytes
        self.capacity = max_inflight + max_queue
        self.wait_timeout = wait_timeout
        self.slots = asyncio.Semaphore(max_inflight)
        self.image_slot = asyncio.Semaphore(1)
        self.image_queue_byte_limit = max_inflight * max_body_bytes
        self.queued_image_bytes = 0
        self.accepted = 0

    @asynccontextmanager
    async def reserve(self, slots, deadline):
        try:
            if slots.locked():
                await asyncio.wait_for(slots.acquire(), timeout=deadline - asyncio.get_running_loop().time())
            else:
                await slots.acquire()
        except asyncio.TimeoutError:
            raise AdmissionError(429, 'Inference admission timed out') from None
        try:
            yield
        finally:
            slots.release()

    async def read_body(self, request):
        raw = bytearray()
        async for chunk in request.stream():
            if len(raw) + len(chunk) > self.max_body_bytes:
                raise AdmissionError(413, 'Request body exceeds the configured byte limit')
            raw.extend(chunk)
        return raw

    async def __call__(self, scope, receive, send):
        if (scope['type'] != 'http' or scope['method'] != 'POST'
                or scope['path'] not in ('/v1/chat/completions', '/v1/completions')):
            return await self.app(scope, receive, send)
        request = Request(scope, receive)
        try:
            try:
                length = int(request.headers.get('content-length', '0'))
            except ValueError:
                raise AdmissionError(400, 'Invalid Content-Length') from None
            if length < 0:
                raise AdmissionError(400, 'Invalid Content-Length')
            if length > self.max_body_bytes:
                raise AdmissionError(413, 'Request body exceeds the configured byte limit')
            if self.accepted >= self.capacity:
                raise AdmissionError(429, 'Inference queue is full')
            self.accepted += 1
            try:
                deadline = asyncio.get_running_loop().time() + self.wait_timeout
                async with AsyncExitStack() as execution:
                    await execution.enter_async_context(self.reserve(self.slots, deadline))
                    try:
                        raw = await asyncio.wait_for(self.read_body(request), timeout=deadline - asyncio.get_running_loop().time())
                    except asyncio.TimeoutError:
                        raise AdmissionError(408, 'Request body timed out') from None
                    try:
                        body = json.loads(raw)
                    except (ValueError, RecursionError):
                        raise AdmissionError(400, 'Invalid JSON') from None
                    image = validate_body(body)
                    if image and self.image_slot.locked():
                        # Keep only the wire bytes while waiting. An image waiting
                        # for another image must not hold a text execution slot.
                        size = len(raw)
                        if self.queued_image_bytes + size > self.image_queue_byte_limit:
                            raise AdmissionError(429, 'Queued image bodies exceed the byte limit')
                        del body
                        self.queued_image_bytes += size
                        try:
                            await execution.aclose()
                            await execution.enter_async_context(self.reserve(self.image_slot, deadline))
                            await execution.enter_async_context(self.reserve(self.slots, deadline))
                            body = json.loads(raw)
                        finally:
                            self.queued_image_bytes -= size
                    elif image:
                        await execution.enter_async_context(self.reserve(self.image_slot, deadline))
                    del raw
                    request.state.inference_body = body
                    return await self.app(scope, receive, send)
            finally:
                self.accepted -= 1
        except ClientDisconnect:
            return
        except AdmissionError as error:
            response = JSONResponse({'error': {'message': str(error), 'code': error.status}},
                                    status_code=error.status)
            await response(scope, receive, send)
