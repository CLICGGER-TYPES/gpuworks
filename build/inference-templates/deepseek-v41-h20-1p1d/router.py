"""OpenAI-compatible router for the single-node SGLang prefill/decode pair."""

import argparse
import asyncio
from contextlib import asynccontextmanager
import json
from pathlib import Path
import re
import secrets
import time

from fastapi import FastAPI, Request
from fastapi.responses import JSONResponse, Response, StreamingResponse
import httpx
import uvicorn
from admission import RequestAdmission


PREFILL_CACHE_LINE = re.compile(r'^(?:# (?:HELP|TYPE|UNIT) )?sglang:(?:token_usage|cache_hit_rate)(?=[{\s]|$)')
PROBE_TIMEOUT = 3.0


def role_metrics(prefill, decode):
    """Report prefill KV occupancy and prefix hits alongside the decode metrics."""
    lines = [line for line in decode.splitlines() if not PREFILL_CACHE_LINE.match(line) and line != '# EOF']
    lines.extend(line for line in prefill.splitlines() if PREFILL_CACHE_LINE.match(line))
    return '\n'.join(lines) + '\n'


def prefill_usage(response):
    response.raise_for_status()
    usage = None
    if 'text/event-stream' in response.headers.get('content-type', ''):
        for line in response.text.splitlines():
            if not line.startswith('data:') or line[5:].strip() == '[DONE]':
                continue
            event = json.loads(line[5:])
            if event.get('error'):
                raise ValueError(f"Prefill error: {event['error']}")
            if event.get('usage'):
                usage = event['usage']
    else:
        usage = response.json().get('usage')
    if not isinstance(usage, dict) or not isinstance(usage.get('prompt_tokens'), int):
        raise ValueError('Prefill response did not report native prompt usage')
    return usage


class PromptTokenMismatch(ValueError):
    """P and D reported different token counts for one request."""


def merge_usage(event, prefill):
    usage = event.get('usage')
    if not isinstance(usage, dict):
        return event
    if usage.get('prompt_tokens') != prefill['prompt_tokens']:
        raise PromptTokenMismatch('P/D native prompt-token counts differ')
    details = dict(usage.get('prompt_tokens_details') or {})
    # SGLang omits prompt details on a valid native usage record with zero cache hits.
    cached = (prefill.get('prompt_tokens_details') or {}).get('cached_tokens', 0)
    if isinstance(cached, int) and not isinstance(cached, bool) and cached >= 0:
        details['cached_tokens'] = cached
    else:
        details.pop('cached_tokens', None)
    usage['prompt_tokens_details'] = details
    return event


async def monitored_lines(response, prefill):
    iterator = response.aiter_lines().__aiter__()
    pending = None
    try:
        while True:
            pending = asyncio.create_task(anext(iterator))
            if not prefill.done():
                await asyncio.wait((pending, prefill), return_when=asyncio.FIRST_COMPLETED)
            if prefill.done():
                prefill.result()
            try:
                line = await pending
            except StopAsyncIteration:
                break
            pending = None
            yield line
    finally:
        if pending:
            pending.cancel()
            await asyncio.gather(pending, return_exceptions=True)


async def wait_for_disconnect(request):
    while (await request.receive())['type'] != 'http.disconnect':
        pass


async def until_disconnect(request, exchange):
    work = asyncio.create_task(exchange)
    disconnected = asyncio.create_task(wait_for_disconnect(request))
    try:
        done, _ = await asyncio.wait((work, disconnected), return_when=asyncio.FIRST_COMPLETED)
        if work in done:
            return await work
        return Response(status_code=499)
    finally:
        for task in (work, disconnected):
            if not task.done():
                task.cancel()
        await asyncio.gather(work, disconnected, return_exceptions=True)


def create_app(prefill_url, decode_url, bootstrap_port=31003, bootstrap_host='127.0.0.1'):
    @asynccontextmanager
    async def lifespan(app):
        timeout = httpx.Timeout(connect=10, read=14400, write=600, pool=600)
        limits = httpx.Limits(max_connections=4096, max_keepalive_connections=128)
        async with httpx.AsyncClient(timeout=timeout, limits=limits, trust_env=False) as client:
            app.state.client = client
            yield

    app = FastAPI(lifespan=lifespan)
    policy = json.loads(Path(__file__).with_name('h20-1p1d.json').read_text())['router']
    app.add_middleware(RequestAdmission, **policy)

    async def probe_workers(path):
        try:
            results = await asyncio.wait_for(asyncio.gather(
                *(app.state.client.get(url + path, timeout=PROBE_TIMEOUT) for url in (prefill_url, decode_url)),
                return_exceptions=True), timeout=PROBE_TIMEOUT)
        except asyncio.TimeoutError:
            return ()
        if all(isinstance(result, httpx.Response) and result.status_code == 200 for result in results):
            return results
        return ()

    @app.get('/health')
    async def health():
        if await probe_workers('/health'):
            return Response('OK')
        return Response('Workers unavailable', status_code=503)

    @app.get('/metrics')
    async def metrics():
        results = await probe_workers('/metrics')
        if not results:
            return Response('Worker metrics unavailable', status_code=503)
        p, d = results
        return Response(role_metrics(p.text, d.text), media_type='text/plain; version=0.0.4')

    @app.get('/v1/models')
    @app.get('/model_info')
    @app.get('/get_model_info')
    async def get_native(request: Request):
        path = request.url.path
        url = httpx.URL(decode_url + path).copy_with(query=request.scope['query_string'])
        try:
            response = await app.state.client.get(url)
        except httpx.RequestError as error:
            print(json.dumps({
                'event': 'worker_error',
                'worker': 'decode',
                'stage': 'model_info',
                'path': path,
                'request_id': request.headers.get('x-request-id', '')[:128],
                'error_type': type(error).__name__,
            }), flush=True)
            return Response('Decode worker unavailable', status_code=502)
        return Response(response.content, status_code=response.status_code,
                        media_type=response.headers.get('content-type'))

    @app.post('/v1/chat/completions')
    @app.post('/v1/completions')
    async def infer(request: Request):
        return await until_disconnect(request, forward(request, request.state.inference_body))

    async def forward(request, body):
        room = secrets.randbits(63)
        body.update(bootstrap_host=bootstrap_host, bootstrap_port=bootstrap_port, bootstrap_room=room)
        headers = {key: value for key, value in request.headers.items()
                   if key.lower() not in ('host', 'connection', 'content-length', 'transfer-encoding')}
        headers['accept-encoding'] = 'identity'
        client = app.state.client
        path = request.url.path

        def log(event, **values):
            print(json.dumps(dict(event=event, bootstrap_room=room,
                                  request_id=request.headers.get('x-request-id', '')[:128],
                                  monotonic=time.monotonic(), **values)),
                  flush=True)

        async def fetch_prefill():
            # The router requires native prompt usage even when the downstream client
            # requests only streamed deltas. Non-streaming P replies include usage.
            prefill_body = dict(body, stream=False)
            prefill_body.pop('stream_options', None)
            response = await client.post(prefill_url + path, json=prefill_body, headers=headers)
            usage = prefill_usage(response)
            log('prefill_done', prompt_tokens=usage['prompt_tokens'],
                cached_tokens=(usage.get('prompt_tokens_details') or {}).get('cached_tokens'))
            return usage

        p_task = asyncio.create_task(fetch_prefill())
        d_task = asyncio.create_task(client.send(client.build_request('POST', decode_url + path,
                                                                     json=body, headers=headers), stream=True))
        decode = None

        async def cleanup():
            for task in (p_task, d_task):
                if not task.done():
                    task.cancel()
            results = await asyncio.gather(p_task, d_task, return_exceptions=True)
            for result in results:
                if isinstance(result, httpx.Response):
                    await result.aclose()

        def log_failure(stage, error):
            worker = 'prefill' if p_task.done() and not p_task.cancelled() and p_task.exception() is error else 'decode'
            if isinstance(error, PromptTokenMismatch):
                worker = 'prefill/decode'
            fields = {'worker': worker, 'stage': stage, 'error_type': type(error).__name__}
            if isinstance(error, httpx.HTTPStatusError):
                fields['upstream_status'] = error.response.status_code
            log('worker_error', **fields)

        try:
            await asyncio.wait((p_task, d_task), return_when=asyncio.FIRST_COMPLETED)
            if p_task.done():
                p_task.result()
            decode = await d_task
            if decode.status_code >= 400:
                if decode.status_code >= 500:
                    log('worker_error', worker='decode', stage='response', upstream_status=decode.status_code)
                content = await decode.aread()
                response = Response(content, status_code=decode.status_code,
                                    media_type=decode.headers.get('content-type'))
                await cleanup()
                return response
            # Start both workers together, but send HTTP headers only after P accepts.
            await p_task
        except asyncio.CancelledError:
            await cleanup()
            raise
        except httpx.HTTPStatusError as error:
            await cleanup()
            status = error.response.status_code
            if 400 <= status < 500:
                return Response(error.response.content, status_code=status,
                                media_type=error.response.headers.get('content-type'))
            log_failure('worker_request', error)
            return JSONResponse({'error': {'message': 'PD worker request failed', 'type': 'pd_gateway_error'}}, status_code=502)
        except Exception as error:
            log_failure('worker_request', error)
            await cleanup()
            return JSONResponse({'error': {'message': 'PD worker request failed', 'type': 'pd_gateway_error'}}, status_code=502)

        if not body.get('stream', False):
            try:
                content = await decode.aread()
                result = merge_usage(json.loads(content), await p_task)
                return JSONResponse(result, status_code=decode.status_code)
            except Exception as error:
                log_failure('response', error)
                return JSONResponse({'error': {'message': 'PD worker request failed', 'type': 'pd_gateway_error'}}, status_code=502)
            finally:
                await cleanup()

        async def stream():
            first_visible = False

            async def disconnect():
                await wait_for_disconnect(request)
                await cleanup()

            disconnected = asyncio.create_task(disconnect())
            try:
                async for line in monitored_lines(decode, p_task):
                    if line.startswith('data:'):
                        data = line[5:].strip()
                        if data == '[DONE]':
                            await p_task
                        else:
                            event = json.loads(data)
                            choices = event.get('choices') or [{}]
                            delta = choices[0].get('delta') or {}
                            visible = any(delta.get(key) for key in ('content', 'reasoning', 'reasoning_content'))
                            visible = visible or bool(choices[0].get('text'))
                            if visible and not first_visible:
                                log('decode_first_visible', prefill_complete=p_task.done())
                                first_visible = True
                            if event.get('usage'):
                                event = merge_usage(event, await p_task)
                                line = 'data: ' + json.dumps(event, ensure_ascii=False, separators=(',', ':'))
                    yield line + '\n'
                await p_task
            except Exception as error:
                log_failure('stream', error)
                yield 'data: ' + json.dumps({'error': {'message': 'PD worker request failed', 'type': 'pd_gateway_error'}}) + '\n\n'
            finally:
                disconnected.cancel()
                await asyncio.gather(disconnected, return_exceptions=True)
                await cleanup()

        return StreamingResponse(stream(), media_type='text/event-stream', headers={'Cache-Control': 'no-cache'})

    return app


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--prefill-url', default='http://127.0.0.1:31001')
    parser.add_argument('--decode-url', default='http://127.0.0.1:31002')
    parser.add_argument('--bootstrap-host', default='127.0.0.1')
    parser.add_argument('--bootstrap-port', type=int, default=31003)
    parser.add_argument('--host', default='127.0.0.1')
    parser.add_argument('--port', type=int, default=31300)
    args = parser.parse_args()
    uvicorn.run(create_app(args.prefill_url, args.decode_url, args.bootstrap_port, args.bootstrap_host),
                host=args.host, port=args.port, backlog=2048, log_level='info')
