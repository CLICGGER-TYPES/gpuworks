"""Verify the checked-in launcher archives and test each inference template."""

from pathlib import Path
import subprocess
import sys
import tempfile
import venv


def test_template(directory, python):
    packer = directory / 'pack_launcher.py'
    if packer.is_file():
        subprocess.run([python, '-B', packer.name, '--check'], cwd=directory, check=True)
    subprocess.run([python, '-B', '-m', 'unittest', 'discover', '-p', 'test_*.py'],
                   cwd=directory, check=True)


def main():
    for directory in sorted((Path(__file__).resolve().parent / 'inference-templates').iterdir()):
        if not directory.is_dir() or not any(directory.glob('test_*.py')):
            continue
        print(f'Testing {directory.name}', flush=True)
        requirements = directory / 'requirements-test.txt'
        if not requirements.is_file():
            test_template(directory, sys.executable)
            continue
        with tempfile.TemporaryDirectory(prefix='inference-template-tests-') as temporary:
            environment = Path(temporary)
            venv.create(environment, with_pip=True)
            python = environment / ('Scripts/python.exe' if sys.platform == 'win32' else 'bin/python')
            subprocess.run([python, '-m', 'pip', 'install', '-r', str(requirements)], check=True)
            test_template(directory, python)


if __name__ == '__main__':
    main()
