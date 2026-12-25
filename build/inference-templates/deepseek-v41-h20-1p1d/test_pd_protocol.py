import unittest
from unittest.mock import Mock

from pd_protocol import PromptTokenMismatch, merge_usage, prefill_usage, role_metrics


class ProtocolTests(unittest.TestCase):
    def test_cache_metrics_come_only_from_prefill(self):
        prefill = 'sglang:token_usage 0.3\nsglang:decode_throughput 1'
        decode = 'sglang:token_usage 0.9\nsglang:cache_hit_rate 1\nsglang:decode_throughput 42\n# EOF'
        self.assertEqual(role_metrics(prefill, decode), 'sglang:decode_throughput 42\nsglang:token_usage 0.3\n')

    def test_stream_uses_prefill_cache_details_and_decode_completion_count(self):
        response = Mock(headers={'content-type': 'text/event-stream'})
        response.text = ('data: {"choices":[]}\n'
                         'data: {"usage":{"prompt_tokens":8,"prompt_tokens_details":{"cached_tokens":3}}}\n'
                         'data: [DONE]\n')
        event = {'usage': {'prompt_tokens': 8, 'completion_tokens': 4}}
        usage = merge_usage(event, prefill_usage(response))['usage']
        self.assertEqual(usage['prompt_tokens_details']['cached_tokens'], 3)
        self.assertEqual(usage['completion_tokens'], 4)

    def test_json_omitted_cache_details_mean_zero_hits(self):
        response = Mock(headers={'content-type': 'application/json'})
        response.json.return_value = {'usage': {'prompt_tokens': 8}}
        event = {'usage': {'prompt_tokens': 8, 'prompt_tokens_details': {'cached_tokens': 7}}}
        usage = merge_usage(event, prefill_usage(response))['usage']
        self.assertEqual(usage['prompt_tokens_details']['cached_tokens'], 0)

    def test_missing_or_inconsistent_prompt_counts_are_rejected(self):
        response = Mock(headers={'content-type': 'text/event-stream'}, text='data: [DONE]')
        with self.assertRaises(ValueError):
            prefill_usage(response)
        with self.assertRaises(PromptTokenMismatch):
            merge_usage({'usage': {'prompt_tokens': 8}}, {'prompt_tokens': 7})
