"""Own P, D and Router as one foreground workload with one failure boundary."""
import argparse
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import threading
import time
import urllib.request

from configuration import make_commands


class Supervisor:
    def __init__(self, commands):
        self.commands = commands
        self.children = {}
        self.stopping = threading.Event()
        self.readers = []

    def start(self, role):
        command = self.commands[role]
        child = subprocess.Popen(command['argv'], env=command['env'], start_new_session=True,
                                 stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
                                 encoding='utf-8', errors='replace', bufsize=1)
        self.children[role] = child
        reader = threading.Thread(target=self.forward_logs, args=(role, child), daemon=True)
        reader.start()
        self.readers.append(reader)
        print(json.dumps({'event': 'role_started', 'role': role, 'pid': child.pid}), flush=True)

    @staticmethod
    def forward_logs(role, child):
        for line in child.stdout:
            print(f'[{role}] {line}', end='', flush=True)

    def check_children(self):
        for role, child in self.children.items():
            if child.poll() is not None:
                raise RuntimeError(f'{role} exited with status {child.returncode}')
        if self.stopping.is_set():
            raise InterruptedError('Container shutdown requested')

    def wait_healthy(self, role, deadline):
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        while True:
            self.check_children()
            if time.monotonic() > deadline:
                raise TimeoutError(role + ' did not become healthy before startup deadline')
            try:
                with opener.open(self.commands[role]['url'] + '/health', timeout=3) as response:
                    if response.status == 200:
                        print(json.dumps({'event': 'role_healthy', 'role': role}), flush=True)
                        return
            except (OSError, urllib.error.URLError):
                pass
            self.stopping.wait(1)

    def stop(self):
        # The process groups include torchrun/rank workers, not only HTTP parents.
        for child in reversed(list(self.children.values())):
            try:
                os.killpg(child.pid, signal.SIGTERM)
            except ProcessLookupError:
                pass
        deadline = time.monotonic() + 5
        for child in self.children.values():
            try:
                child.wait(timeout=max(.01, deadline - time.monotonic()))
            except subprocess.TimeoutExpired:
                pass
        for child in self.children.values():
            try:
                os.killpg(child.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
        for role, child in self.children.items():
            try:
                child.wait(timeout=10)
            except subprocess.TimeoutExpired:
                print(json.dumps({'event': 'worker_stop_timeout', 'role': role, 'pid': child.pid}),
                      file=sys.stderr, flush=True)
        for reader in self.readers:
            reader.join(timeout=2)

    def run(self, timeout):
        def interrupted(_signum, _frame):
            self.stopping.set()
        for signum in [signal.SIGTERM, signal.SIGINT]:
            signal.signal(signum, interrupted)
        deadline = time.monotonic() + timeout
        try:
            for role in ['decode', 'prefill']:
                self.start(role)
            for role in ['decode', 'prefill']:
                self.wait_healthy(role, deadline)
            self.start('router')
            self.wait_healthy('router', deadline)
            print(json.dumps({'event': 'ready', 'roles': list(self.children)}), flush=True)
            while not self.stopping.wait(1):
                self.check_children()
            return 0
        except InterruptedError:
            if self.stopping.is_set():
                return 0
            raise
        finally:
            self.stop()


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--model-path', required=True)
    parser.add_argument('--served-model-name', required=True)
    parser.add_argument('--host', default='0.0.0.0')
    parser.add_argument('--port', type=int, required=True)
    parser.add_argument('--cache-dir', default='/root/.cache/gpuworks-deepseek-pd')
    parser.add_argument('--startup-timeout', type=int, default=3600)
    parser.add_argument('--nnodes', type=int, default=1)
    parser.add_argument('--check', action='store_true')
    args = parser.parse_args()
    model = Path(args.model_path)
    if not (model / 'config.json').is_file() or not (model / 'model.safetensors.index.json').is_file():
        raise ValueError('Model config and shard index must already be mounted')
    if args.nnodes != 1:
        raise ValueError('This eight-GPU P/D profile requires a single node')
    index = json.loads((model / 'model.safetensors.index.json').read_text())
    for name in set(index['weight_map'].values()):
        shard = (model / name).resolve()
        if not shard.is_relative_to(model.resolve()) or not shard.is_file() or not shard.stat().st_size:
            raise ValueError('Missing or invalid model shard: ' + name)
    if not 1 <= args.port <= 65535 or args.startup_timeout < 1:
        raise ValueError('Invalid API port or startup timeout')
    commands, devices = make_commands(args)
    print(json.dumps({'event': 'resolved', 'devices': devices,
                      'commands': {role: item['argv'] for role, item in commands.items()}}), flush=True)
    if args.check:
        return 0
    return Supervisor(commands).run(args.startup_timeout)


if __name__ == '__main__':
    try:
        sys.exit(main())
    except Exception as error:
        print(json.dumps({'event': 'fatal', 'error': str(error)}), file=sys.stderr, flush=True)
        sys.exit(1)
