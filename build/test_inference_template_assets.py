"""Verify the checked-in launcher archives and test each inference template."""

from pathlib import Path
import subprocess
import sys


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
        test_template(directory, sys.executable)


if __name__ == '__main__':
    main()
