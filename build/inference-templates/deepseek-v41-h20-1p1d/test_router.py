import asyncio
from importlib.util import find_spec
import json
import unittest
from contextlib import AsyncExitStack
from unittest.mock import patch

if any(find_spec(name) is None for name in ('httpx', 'fastapi', 'uvicorn')):
    raise unittest.SkipTest('Install requirements-test.txt to run the H20 router tests')

import httpx

from router import create_app
from admission import RequestAdmission


class RouterTests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.stack = AsyncExitStack()
        self.addAsyncCleanup(self.stack.aclose)
        self.app = create_app('http://p', 'http://d')
        self.requests = []

        async def upstream(request):
            self.requests.append(request)
            return await self.reply(request)

        self.app.state.client = await self.stack.enter_async_context(
            httpx.AsyncClient(transport=httpx.MockTransport(upstream)))
        self.router = await self.stack.enter_async_context(
            httpx.AsyncClient(transport=httpx.ASGITransport(app=self.app), base_url='http://router'))

    async def test_metrics_use_prefill_cache_gauges_and_decode_other_series(self):
        async def reply(request):
            role = request.url.host
            kv = '0.31' if role == 'p' else '0.87'
            return httpx.Response(200, text=(
                '# HELP sglang:token_usage Used KV fraction\n'
                '# TYPE sglang:token_usage gauge\n'
                f'sglang:token_usage{{worker="{role}"}} {kv}\n'
                '# TYPE sglang:cache_hit_rate gauge\n'
                f'sglang:cache_hit_rate{{worker="{role}"}} {0.99 if role == "p" else 0}\n'
                f'sglang:num_running_reqs{{worker="{role}"}} 2\n'))
        self.reply = reply
        result = await self.router.get('/metrics')
        self.assertEqual(result.status_code, 200)
        self.assertIn('sglang:token_usage{worker="p"} 0.31', result.text)
        self.assertNotIn('sglang:token_usage{worker="d"}', result.text)
        self.assertEqual(result.text.count('# TYPE sglang:token_usage'), 1)
        self.assertIn('sglang:cache_hit_rate{worker="p"} 0.99', result.text)
        self.assertNotIn('sglang:cache_hit_rate{worker="d"}', result.text)
        self.assertEqual(result.text.count('# TYPE sglang:cache_hit_rate'), 1)
        self.assertIn('sglang:num_running_reqs{worker="d"}', result.text)
        self.assertNotIn('sglang:num_running_reqs{worker="p"}', result.text)

    async def test_missing_prefill_series_never_falls_back_to_decode(self):
        async def reply(request):
            return httpx.Response(200, text=('sglang:token_usage 0.99\nsglang:cache_hit_rate 0\n'
                                              if request.url.host == 'd' else ''))
        self.reply = reply
        response = await self.router.get('/metrics')
        self.assertEqual(response.status_code, 200)
        self.assertNotIn('sglang:token_usage', response.text)
        self.assertNotIn('sglang:cache_hit_rate', response.text)

    async def test_worker_probes_time_out_and_recover(self):
        for path in ('/health', '/metrics'):
            with self.subTest(path=path):
                cancelled = asyncio.Event()

                async def stalled(request):
                    self.assertEqual(request.extensions['timeout']['read'], 0.1)
                    if request.url.host == 'p':
                        try:
                            await asyncio.Event().wait()
                        finally:
                            cancelled.set()
                    return httpx.Response(200)

                self.reply = stalled
                with patch('router.PROBE_TIMEOUT', 0.1):
                    response = await asyncio.wait_for(self.router.get(path), 2)
                self.assertEqual(response.status_code, 503)
                self.assertTrue(cancelled.is_set())

                async def recovered(request):
                    return httpx.Response(200)

                self.reply = recovered
                self.assertEqual((await self.router.get(path)).status_code, 200)

    async def test_admission_checks_bytes_and_does_not_cap_output_at_120k(self):
        async def reply(request):
            self.assertEqual(json.loads(request.content)['max_tokens'], 300000)
            return httpx.Response(200, json={'usage': {'prompt_tokens': 10}})
        self.reply = reply
        path = '/v1/completions'
        result = await self.router.post(path, content=b'{}', headers={'content-length': '8388609'})
        self.assertEqual(result.status_code, 413)
        async def oversized():
            yield b'x' * (8 * 1024 * 1024)
            yield b'x'
        self.assertEqual((await self.router.post(path, content=oversized())).status_code, 413)
        for body in ({'n': 2}, {'prompt': ['a', 'b']}, {'max_tokens': False}):
            self.assertEqual((await self.router.post(path, json=body)).status_code, 400)
        self.assertEqual(self.requests, [])
        result = await self.router.post(path, json={'prompt': 'hi', 'max_tokens': 300000})
        self.assertEqual(result.status_code, 200)
        self.assertEqual(len(self.requests), 2)

    async def test_image_slot_and_queue_cover_the_response_lifetime(self):
        entered = asyncio.Queue()
        release = asyncio.Event()

        async def held_response(scope, receive, send):
            marker = scope['state']['inference_body']['id']
            await send({'type': 'http.response.start', 'status': 200, 'headers': []})
            await entered.put(marker)
            if marker == 1:
                await release.wait()
            await send({'type': 'http.response.body', 'body': b'done'})

        app = RequestAdmission(held_response, max_body_bytes=1024, max_inflight=2,
                               max_queue=1, wait_timeout=2)
        async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url='http://r') as client:
            async def post(marker, image):
                content = [{'type': 'image_url'}] if image else 'text'
                return await client.post('/v1/chat/completions',
                                         json={'id': marker, 'messages': [{'content': content}]})
            first = asyncio.create_task(post(1, True))
            self.assertEqual(await asyncio.wait_for(entered.get(), 1), 1)
            second = asyncio.create_task(post(2, True))
            try:
                self.assertEqual((await asyncio.wait_for(post(3, False), 1)).status_code, 200)
                self.assertEqual(await entered.get(), 3)
                self.assertFalse(second.done())
                app_with_one_slot = RequestAdmission(held_response, max_body_bytes=1024, max_inflight=1,
                                                     max_queue=0, wait_timeout=2)
                async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app_with_one_slot),
                                             base_url='http://r') as single:
                    busy = asyncio.create_task(single.post('/v1/completions', json={'id': 1}))
                    try:
                        await asyncio.wait_for(entered.get(), 1)
                        self.assertEqual((await single.post('/v1/completions', json={'id': 4})).status_code, 429)
                    finally:
                        release.set()
                        await busy
            finally:
                release.set()
                self.assertEqual([reply.status_code for reply in await asyncio.gather(first, second)], [200, 200])
            self.assertEqual((await post(5, True)).status_code, 200)

    async def test_waiting_image_byte_budget_is_released_on_cancellation(self):
        running = asyncio.Event()
        release = asyncio.Event()

        async def worker(scope, receive, send):
            running.set()
            await release.wait()
            await send({'type': 'http.response.start', 'status': 200, 'headers': []})
            await send({'type': 'http.response.body', 'body': b'ok'})

        raw = json.dumps({'messages': [{'content': [{'type': 'image_url'}]}]}).encode()
        async def body(sent):
            yield raw
            sent.set()

        app = RequestAdmission(worker, max_body_bytes=len(raw), max_inflight=2,
                               max_queue=4, wait_timeout=3)
        async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url='http://r') as client:
            path = '/v1/chat/completions'
            first = asyncio.create_task(client.post(path, content=raw))
            pending = []
            try:
                await asyncio.wait_for(running.wait(), 1)
                for _ in range(2):
                    sent = asyncio.Event()
                    pending.append(asyncio.create_task(client.post(path, content=body(sent))))
                    await asyncio.wait_for(sent.wait(), 1)
                refused = await asyncio.wait_for(client.post(path, content=raw), 1)
                self.assertEqual(refused.status_code, 429)
                self.assertIn('byte limit', refused.json()['error']['message'])
                discarded = pending.pop()
                discarded.cancel()
                with self.assertRaises(asyncio.CancelledError):
                    await discarded
                sent = asyncio.Event()
                pending.append(asyncio.create_task(client.post(path, content=body(sent))))
                await asyncio.wait_for(sent.wait(), 1)
                self.assertFalse(pending[-1].done())
                release.set()
                self.assertTrue(all(r.status_code == 200 for r in await asyncio.gather(first, *pending)))
            finally:
                release.set()
                await asyncio.gather(first, *pending, return_exceptions=True)

    async def test_plain_stream_keeps_client_protocol_and_waits_for_prefill(self):
        async def reply(request):
            body = json.loads(request.content)
            self.assertNotIn('stream_options', body)
            if request.url.host == 'p':
                self.assertFalse(body['stream'])
                await asyncio.sleep(0.01)
                return httpx.Response(200, json={'usage': {'prompt_tokens': 4}})
            self.assertTrue(body['stream'])
            return httpx.Response(200, headers={'content-type': 'text/event-stream'},
                                  text='data: {"choices":[{"delta":{"content":"hello"}}]}\n\ndata: [DONE]\n\n')
        self.reply = reply
        result = await self.router.post('/v1/chat/completions', json={'stream': True})
        self.assertEqual(result.status_code, 200)
        self.assertIn('"hello"', result.text)
        self.assertEqual(result.text.rstrip().splitlines()[-1], 'data: [DONE]')
        self.assertNotIn('"error"', result.text)
        self.assertEqual(len(self.requests), 2)

    async def test_zero_cache_from_prefill_and_native_get_query(self):
        async def reply(request):
            if request.method == 'GET':
                self.assertEqual(request.url.query, b'a=1&a=2')
                return httpx.Response(200, json={'ok': True})
            return httpx.Response(200, json={'usage': {'prompt_tokens': 4}})
        self.reply = reply
        result = await self.router.post('/v1/completions', json={'stream': False})
        self.assertEqual(result.status_code, 200)
        self.assertEqual(result.json()['usage']['prompt_tokens_details']['cached_tokens'], 0)
        self.assertEqual((await self.router.get('/get_model_info?a=1&a=2')).status_code, 200)

    async def test_native_get_allowlist(self):
        async def reply(request):
            self.assertEqual(request.url.host, 'd')
            return httpx.Response(200, json={'path': request.url.path})

        self.reply = reply
        for path in ('/v1/models', '/model_info', '/get_model_info'):
            with self.subTest(path=path):
                result = await self.router.get(path)
                self.assertEqual(result.status_code, 200)
                self.assertEqual(result.json()['path'], path)
        for path in ('/server_info', '/get_server_info', '/debug/private'):
            with self.subTest(path=path):
                self.assertEqual((await self.router.get(path)).status_code, 404)
        self.assertEqual(len(self.requests), 3)

    async def test_native_get_unavailable_logs_worker_without_query_or_error_detail(self):
        async def reply(request):
            raise httpx.ConnectError('private upstream detail', request=request)

        self.reply = reply
        with patch('builtins.print') as printed:
            result = await self.router.get('/v1/models?private=query', headers={'X-Request-ID': 'models-42'})
        self.assertEqual(result.status_code, 502)
        printed.assert_called_once()
        event = json.loads(printed.call_args.args[0])
        self.assertEqual(event, {
            'event': 'worker_error',
            'worker': 'decode',
            'stage': 'model_info',
            'path': '/v1/models',
            'request_id': 'models-42',
            'error_type': 'ConnectError',
        })

    async def test_upstream_errors_keep_request_errors_and_map_worker_failure(self):
        for role, status, expected in [('p', 400, 400), ('p', 503, 502), ('d', 422, 422)]:
            with self.subTest(role=role, status=status):
                async def reply(request):
                    if request.url.host == role:
                        return httpx.Response(status, json={'error': 'worker rejected request'})
                    return httpx.Response(200, json={'usage': {'prompt_tokens': 4}})
                self.reply = reply
                response = await self.router.post('/v1/chat/completions', json={})
                self.assertEqual(response.status_code, expected)

    async def test_mismatched_usage_returns_502_and_logs_request_id(self):
        async def reply(request):
            tokens = 4 if request.url.host == 'p' else 5
            return httpx.Response(200, json={'usage': {'prompt_tokens': tokens}})
        self.reply = reply
        with patch('builtins.print') as printed:
            response = await self.router.post('/v1/completions', json={'prompt': 'private prompt'},
                                              headers={'X-Request-ID': 'usage-42'})
        self.assertEqual(response.status_code, 502)
        self.assertEqual(response.json()['error']['type'], 'pd_gateway_error')
        events = [json.loads(call.args[0]) for call in printed.call_args_list]
        failure, = [event for event in events if event['event'] == 'worker_error']
        self.assertEqual((failure['worker'], failure['error_type'], failure['request_id']),
                         ('prefill/decode', 'PromptTokenMismatch', 'usage-42'))
        self.assertNotIn('private prompt', json.dumps(events))

    async def test_connect_error_identifies_the_unavailable_worker(self):
        for host, worker in [('p', 'prefill'), ('d', 'decode')]:
            with self.subTest(worker=worker):
                async def reply(request):
                    if request.url.host == host:
                        raise httpx.ConnectError('cannot connect', request=request)
                    return httpx.Response(200, json={'usage': {'prompt_tokens': 4}})
                self.reply = reply
                with patch('builtins.print') as printed:
                    response = await self.router.post('/v1/completions', json={'prompt': 'hi'})
                self.assertEqual(response.status_code, 502)
                logs = [json.loads(call.args[0]) for call in printed.call_args_list]
                error, = [row for row in logs if row['event'] == 'worker_error']
                self.assertEqual((error['worker'], error['error_type']), (worker, 'ConnectError'))

    async def test_stream_preserves_late_prefill_rejection(self):
        decode_headers = asyncio.Event()

        async def reply(request):
            if request.url.host == 'd':
                decode_headers.set()
                return httpx.Response(200, text='data: [DONE]\n\n')
            await decode_headers.wait()
            await asyncio.sleep(0.01)
            return httpx.Response(400, json={'error': 'context exceeded'})

        self.reply = reply
        response = await self.router.post('/v1/chat/completions', json={'stream': True})
        self.assertEqual(response.status_code, 400)
        self.assertEqual(response.json()['error'], 'context exceeded')

    async def test_stream_disconnect_closes_decode_without_a_second_receiver(self):
        closed = asyncio.Event()
        queue = asyncio.Queue()
        queue.put_nowait({'type': 'http.request', 'body': b'{"stream": true}'})
        listening = False
        duplicate = False

        class Decode(httpx.AsyncByteStream):
            async def __aiter__(self):
                yield b'data: {"choices":[{"text":"ok"}]}\n\n'
                await asyncio.Event().wait()

            async def aclose(self):
                closed.set()

        async def reply(request):
            if request.url.host == 'p':
                return httpx.Response(200, json={'usage': {'prompt_tokens': 4}})
            return httpx.Response(200, stream=Decode())

        async def receive():
            nonlocal listening, duplicate
            if listening:
                duplicate = True
            listening = True
            try:
                return await queue.get()
            finally:
                listening = False

        async def send(message):
            if message['type'] == 'http.response.body' and message.get('body'):
                await asyncio.sleep(0)
                queue.put_nowait({'type': 'http.disconnect'})

        self.reply = reply
        scope = {'type': 'http', 'method': 'POST', 'path': '/v1/chat/completions',
                 'scheme': 'http', 'headers': [], 'query_string': b'',
                 'server': ('router', 80), 'http_version': '1.1'}
        await asyncio.wait_for(self.app(scope, receive, send), 3)
        self.assertFalse(duplicate)
        self.assertTrue(closed.is_set())

    async def test_nonstream_disconnect_cancels_both_upstreams(self):
        pending = set()
        cancelled = set()
        both_started = asyncio.Event()
        receive_queue = asyncio.Queue()
        receive_queue.put_nowait({'type': 'http.request', 'body': b'{"stream": false}'})

        async def reply(request):
            role = request.url.host
            pending.add(role)
            if pending == {'p', 'd'}:
                both_started.set()
            try:
                await asyncio.Event().wait()
            finally:
                cancelled.add(role)

        async def send(message):
            pass

        self.reply = reply
        scope = {'type': 'http', 'method': 'POST', 'path': '/v1/chat/completions',
                 'scheme': 'http', 'headers': [], 'query_string': b'',
                 'server': ('router', 80), 'http_version': '1.1'}
        task = asyncio.create_task(self.app(scope, receive_queue.get, send))
        try:
            await asyncio.wait_for(both_started.wait(), 2)
            receive_queue.put_nowait({'type': 'http.disconnect'})
            await asyncio.wait_for(task, 2)
            self.assertEqual(cancelled, {'p', 'd'})
        finally:
            task.cancel()
            await asyncio.gather(task, return_exceptions=True)
