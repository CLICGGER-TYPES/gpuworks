"""Request validation and P/D response accounting shared by the H20 launcher."""

import json
import re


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


PREFILL_CACHE_LINE = re.compile(r'^(?:# (?:HELP|TYPE|UNIT) )?sglang:(?:token_usage|cache_hit_rate)(?=[{\s]|$)')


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
