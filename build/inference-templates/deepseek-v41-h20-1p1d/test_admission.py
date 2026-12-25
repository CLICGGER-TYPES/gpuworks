import unittest

from pd_protocol import AdmissionError, validate_body


class AdmissionTests(unittest.TestCase):
    def test_null_options_are_equivalent_to_missing_fields(self):
        self.assertEqual(validate_body({'n': None, 'messages': None, 'sampling_params': None}), validate_body({}))
        for malformed in ({'n': True}, {'n': 1.0}, {'messages': {}}, {'sampling_params': []}):
            with self.subTest(body=malformed), self.assertRaises(AdmissionError):
                validate_body(malformed)

    def test_accepts_one_image_request_and_rejects_batched_prompts(self):
        message = {'content': [{'type': 'image_url'}]}
        self.assertTrue(validate_body({'messages': [message]}))
        for body in ({'prompt': ['a', 'b']}, {'input_ids': [[1], [2]]}, {'max_tokens': False},
                     {'sampling_params': {'max_new_tokens': 0}}):
            with self.subTest(body=body), self.assertRaises(AdmissionError):
                validate_body(body)
