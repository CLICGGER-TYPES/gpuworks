"""Resolve the single-container GPU partition, NUMA binding and role commands."""
import csv
from contextlib import ExitStack
import errno
import json
import os
from pathlib import Path
import socket
import subprocess
import sys


ROOT = Path(__file__).resolve().parent
# The catalog mounts the launcher separately from the runner's installed kernels.
ENGINE_ROOT = Path('/opt/gpuworks/deepseek-v41-pd')


def bind_range(reservations, width, excluded):
    for _ in range(128):
        with ExitStack() as attempt:
            first = attempt.enter_context(socket.socket())
            first.bind(('127.0.0.1', 0))
            base = first.getsockname()[1]
            ports = range(base, base + width)
            if ports[-1] > 65535 or not excluded.isdisjoint(ports):
                continue
            try:
                for port in ports[1:]:
                    sock = attempt.enter_context(socket.socket())
                    sock.bind(('127.0.0.1', port))
            except OSError as exc:
                if exc.errno in (errno.EADDRINUSE, errno.EACCES):
                    continue
                raise
            reservations.enter_context(attempt.pop_all())
            return base
    raise RuntimeError(f'Cannot allocate {width} consecutive loopback ports')


def allocate_ports(widths, excluded):
    with ExitStack() as reservations:
        return [bind_range(reservations, width, excluded) for width in widths]


def gpu_partition():
    output = subprocess.check_output(['nvidia-smi', '--query-gpu=index,uuid,pci.bus_id',
                                      '--format=csv,noheader,nounits'], text=True)
    rows = [tuple(value.strip() for value in row) for row in csv.reader(output.splitlines())]
    visible = os.environ.get('CUDA_VISIBLE_DEVICES', '')
    requested = visible.split(',') if visible else [row[0] for row in rows]
    if len(requested) != 8 or any(not item or item == '-1' for item in requested):
        raise ValueError('The profile requires exactly eight assigned GPUs on one node')
    selected = []
    for device in requested:
        matches = [r for r in rows if r[0] == device or r[1] == device or
                   (device.startswith('GPU-') and r[1].startswith(device))]
        if len(matches) != 1:
            raise ValueError('Cannot resolve an assigned GPU: ' + device)
        selected.append(matches[0])
    if len({r[1] for r in selected}) != 8:
        raise ValueError('Duplicate assigned GPU')
    return {'prefill': selected[:4], 'decode': selected[4:]}


def numa_command(devices):
    nodes = set()
    for _, _, bus in devices:
        domain, rest = bus.split(':', 1)
        pci = f'{int(domain, 16):04x}:' + rest.lower()
        node = int((Path('/sys/bus/pci/devices') / pci / 'numa_node').read_text())
        if node < 0:
            online = Path('/sys/devices/system/node/online').read_text().strip()
            if not online.isdecimal():
                raise ValueError(f'GPU {pci} has no NUMA affinity on a multi-node host ({online})')
            node = int(online)
        nodes.add(node)
    node_list = ','.join(map(str, sorted(nodes)))
    return ['numactl', '--cpunodebind=' + node_list, '--membind=' + node_list]


def role_environment(role, devices, cache):
    profile = json.loads((ROOT / 'h20-1p1d.json').read_text())
    env = dict(os.environ, **profile['roles'][role]['env'])
    home = cache / role
    home.mkdir(parents=True, exist_ok=True)
    env.update(CUDA_VISIBLE_DEVICES=','.join(gpu[1] for gpu in devices),
               HOME=str(home), XDG_CACHE_HOME=str(home / '.cache'),
               HF_HOME=str(home / '.cache/huggingface'),
               TRITON_CACHE_DIR=str(home / '.cache/triton'),
               TORCHINDUCTOR_CACHE_DIR=str(home / '.cache/torchinductor'),
               TORCH_EXTENSIONS_DIR=str(home / '.cache/torch_extensions'),
               CUDA_CACHE_PATH=str(home / '.nv/ComputeCache'),
               PYTHONUNBUFFERED='1')
    env.update(HTTP_PROXY='', HTTPS_PROXY='', ALL_PROXY='',
               http_proxy='', https_proxy='', all_proxy='',
               NO_PROXY='127.0.0.1,localhost', no_proxy='127.0.0.1,localhost')
    if role == 'prefill':
        # Read the installed engine's native switch names from its release profile.
        engine_profile = json.loads((ENGINE_ROOT / 'h20-4p4d.json').read_text())
        native = engine_profile['roles']['prefill']['env']
        for switch in ('DSV41_WOA_FP8', 'ENGRAM_PACKED_CP4'):
            names = [key for key in native if key.endswith('_' + switch)]
            if len(names) != 1:
                raise ValueError(f'Expected one engine setting for {switch}, found {len(names)}')
            env[names[0]] = env.pop('GPUWORKS_' + switch)
        env['PYTHONPATH'] = str(ENGINE_ROOT / 'runtime') + ':' + str(ENGINE_ROOT / 'prefill')
    else:
        env['PYTHONPATH'] = ''
    return env


def make_commands(args):
    profile = json.loads((ROOT / 'h20-1p1d.json').read_text())
    devices = gpu_partition()
    decode_args = profile['roles']['decode']['args']
    dp = int(decode_args[decode_args.index('--dp') + 1])
    # PortArgs.init_new binds six fixed TCP ports after dist-init and one per DP rank.
    p_api, d_api, bootstrap, p_dist, d_dist = allocate_ports([1, 1, 1, 1, 7 + dp], {args.port})
    commands = {}
    for role, port, dist_port in [('prefill', p_api, p_dist), ('decode', d_api, d_dist)]:
        argv = numa_command(devices[role]) + [sys.executable, '-u', '-m', 'sglang.launch_server']
        argv += profile['roles'][role]['args']
        argv += ['--model-path', args.model_path, '--served-model-name', args.served_model_name,
                 '--host', '127.0.0.1', '--port', str(port),
                 '--dist-init-addr', '127.0.0.1:' + str(dist_port)]
        if role == 'prefill':
            argv += ['--disaggregation-bootstrap-port', str(bootstrap)]
        commands[role] = {'argv': argv, 'env': role_environment(role, devices[role], Path(args.cache_dir)),
                          'url': f'http://127.0.0.1:{port}'}
    commands['router'] = {
        'argv': [sys.executable, '-u', str(ROOT / 'router.py'), '--prefill-url', commands['prefill']['url'],
                 '--decode-url', commands['decode']['url'], '--bootstrap-host', '127.0.0.1',
                 '--bootstrap-port', str(bootstrap), '--host', args.host, '--port', str(args.port)],
        'env': dict(os.environ, CUDA_VISIBLE_DEVICES='', PYTHONUNBUFFERED='1'),
        'url': f'http://127.0.0.1:{args.port}',
    }
    return commands, {role: [gpu[1] for gpu in values] for role, values in devices.items()}
