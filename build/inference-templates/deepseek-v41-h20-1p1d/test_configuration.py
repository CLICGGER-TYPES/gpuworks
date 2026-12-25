import argparse
from contextlib import ExitStack
import errno
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import MagicMock, patch

import configuration


class ConfigurationTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        engine = Path(temporary.name)
        override = patch.object(configuration, 'ENGINE_ROOT', engine)
        override.start()
        self.addCleanup(override.stop)
        self.native_env = {'ENGINE_DSV41_WOA_FP8': '1', 'ENGINE_ENGRAM_PACKED_CP4': 'sorted',
                           'ENGINE_CANDIDATE_CHECK': '1'}
        self.engine_profile = engine / 'h20-4p4d.json'
        self.write_engine_profile()

    def write_engine_profile(self):
        self.engine_profile.write_text(json.dumps({'roles': {'prefill': {'env': self.native_env}}}))

    def test_ambiguous_native_switch_is_rejected(self):
        self.native_env['ALTERNATE_DSV41_WOA_FP8'] = '1'
        self.write_engine_profile()
        with self.assertRaisesRegex(ValueError, 'Expected one engine setting for DSV41_WOA_FP8'):
            configuration.role_environment('prefill', [], self.engine_profile.parent)

    def test_unknown_pci_affinity_on_a_single_numa_host(self):
        devices = [('6', 'GPU-6', '00000000:ca:00.0')]
        with patch.object(Path, 'read_text', side_effect=['-1\n', '0\n']):
            self.assertEqual(configuration.numa_command(devices),
                             ['numactl', '--cpunodebind=0', '--membind=0'])
        with patch.object(Path, 'read_text', side_effect=['-1\n', '0-1\n']):
            with self.assertRaisesRegex(ValueError, 'no NUMA affinity'):
                configuration.numa_command(devices)

    def test_dp_ports_retry_when_last_rank_conflicts_and_release_partial_ranges(self):
        bound = {41010}
        ephemeral = iter([41000, 42000, 43000])
        def create_socket():
            sock = MagicMock()
            sock.__enter__.return_value = sock
            def bind(addr):
                port = addr[1] or next(ephemeral)
                if port in bound:
                    raise OSError(errno.EADDRINUSE, 'in use')
                bound.add(port)
                sock.getsockname.return_value = (addr[0], port)
                sock.__exit__.side_effect = lambda *_: bound.remove(port)
            sock.bind.side_effect = bind
            return sock
        with patch('socket.socket', side_effect=create_socket), ExitStack() as holds:
            self.assertEqual(configuration.bind_range(holds, 11, {42005}), 43000)
            self.assertEqual(bound, {41010, *range(43000, 43011)})
        self.assertEqual(bound, {41010})

    def test_assigned_device_order_becomes_two_disjoint_uuid_groups(self):
        devices = '\n'.join(f'{i}, GPU-{i}, 00000000:{i:02x}:00.0' for i in range(8))
        with patch('subprocess.check_output', return_value=devices), \
             patch.dict('os.environ', {'CUDA_VISIBLE_DEVICES': '7,5,3,1,6,4,2,0'}):
            groups = configuration.gpu_partition()
        self.assertEqual([gpu[1] for gpu in groups['prefill']], ['GPU-7', 'GPU-5', 'GPU-3', 'GPU-1'])
        self.assertEqual([gpu[1] for gpu in groups['decode']], ['GPU-6', 'GPU-4', 'GPU-2', 'GPU-0'])

    def test_duplicate_or_insufficient_assignment_fails(self):
        devices = '\n'.join(f'{i}, GPU-{i}, 00000000:{i:02x}:00.0' for i in range(8))
        for value in ['0,1,2,3', '0,1,2,3,4,5,6,6']:
            with self.subTest(value=value), patch('subprocess.check_output', return_value=devices), \
                 patch.dict('os.environ', {'CUDA_VISIBLE_DEVICES': value}):
                with self.assertRaises(ValueError):
                    configuration.gpu_partition()

    def test_prefill_overrides_and_caches_do_not_leak_to_decoder(self):
        with tempfile.TemporaryDirectory() as directory:
            cache = Path(directory)
            devices = [('0', 'GPU-0', '0000:01:00.0')]
            prefill = configuration.role_environment('prefill', devices, cache)
            decode = configuration.role_environment('decode', devices, cache)
        self.assertIn(str(configuration.ENGINE_ROOT / 'prefill'), prefill['PYTHONPATH'])
        self.assertEqual(decode['PYTHONPATH'], '')
        self.assertNotEqual(prefill['HOME'], decode['HOME'])
        self.assertNotEqual(prefill['TRITON_CACHE_DIR'], decode['TRITON_CACHE_DIR'])
        self.assertEqual(prefill['ENGINE_DSV41_WOA_FP8'], '1')
        self.assertEqual(prefill['ENGINE_ENGRAM_PACKED_CP4'], 'sorted')
        self.assertNotIn('ENGINE_CANDIDATE_CHECK', prefill)
        self.assertNotIn('ENGINE_DSV41_WOA_FP8', decode)
        self.assertEqual(decode['HTTPS_PROXY'], '')

    def test_router_uses_allocated_api_port_and_engines_keep_frozen_parallelism(self):
        groups = {'prefill': [('0', 'GPU-0', '')], 'decode': [('4', 'GPU-4', '')]}
        with tempfile.TemporaryDirectory() as directory, \
             patch.object(configuration, 'gpu_partition', return_value=groups), \
             patch.object(configuration, 'numa_command', return_value=['numactl']):
            args = argparse.Namespace(port=30000, host='0.0.0.0', model_path='/model',
                                      served_model_name='deepseek/v4.1-flash-test', cache_dir=directory)
            commands, _ = configuration.make_commands(args)
        self.assertEqual(commands['router']['argv'][-4:], ['--host', '0.0.0.0', '--port', '30000'])
        for role, mode in [('prefill', 'prefill'), ('decode', 'decode')]:
            argv = commands[role]['argv']
            self.assertEqual(argv[argv.index('--tp') + 1], '4')
            self.assertEqual(argv[argv.index('--disaggregation-mode') + 1], mode)
            self.assertEqual(argv[argv.index('--served-model-name') + 1], 'deepseek/v4.1-flash-test')
            self.assertEqual(argv[argv.index('--speculative-dspark-block-size') + 1], '5')
            self.assertEqual(argv[argv.index('--context-length') + 1], '1000000')
            self.assertNotIn('--language-model-only', argv)
            self.assertNotIn('SGLANG_MAX_NEW_TOKENS_LIMIT', commands[role]['env'])
        p = commands['prefill']['argv']
        for flag, value in {'--chunked-prefill-size': '32768', '--max-prefill-tokens': '262144',
                            '--max-running-requests': '8', '--prefill-max-requests': '8',
                            '--schedule-conservativeness': '1.0', '--mem-fraction-static': '0.68'}.items():
            self.assertEqual(p[p.index(flag) + 1], value)
        d = commands['decode']['argv']
        self.assertEqual(d[d.index('--max-running-requests') + 1], '256')
        self.assertEqual(d[d.index('--mem-fraction-static') + 1], '0.85')
        self.assertIn('--enable-dp-attention', commands['decode']['argv'])
        self.assertEqual(commands['router']['env']['CUDA_VISIBLE_DEVICES'], '')


if __name__ == '__main__':
    unittest.main()
