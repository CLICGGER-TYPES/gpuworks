from importlib.util import find_spec
import unittest

if find_spec('starlette') is None:
    raise unittest.SkipTest('Install requirements-test.txt to run the H20 admission tests')

from admission import AdmissionError, validate_body


class AdmissionTests(unittest.TestCase):
    def test_null_options_are_equivalent_to_missing_fields(self):
        self.assertEqual(validate_body({'n': None, 'messages': None, 'sampling_params': None}), validate_body({}))
        for malformed in ({'n': True}, {'n': 1.0}, {'messages': {}}, {'sampling_params': []}):
            with self.subTest(body=malformed), self.assertRaises(AdmissionError):
                validate_body(malformed)
