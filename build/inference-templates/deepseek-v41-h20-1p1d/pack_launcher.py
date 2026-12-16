"""Package the catalog launcher independently of the H20 engine image."""

import argparse
import gzip
import hashlib
import io
from pathlib import Path
import tarfile


HERE = Path(__file__).resolve().parent
MODEL = HERE.parents[2] / 'internal/server/inferencecatalog/seed/catalog/models/deepseek-ai/deepseek-v4.1-flash-1017'
ASSET = MODEL / 'assets/h20-1p1d-launcher.tar.gz'
FILES = ('admission.py', 'configuration.py', 'h20-1p1d.json', 'pd_protocol.py', 'router.py', 'supervisor.py')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--check', action='store_true')
    args = parser.parse_args()
    buf = io.BytesIO()
    with gzip.GzipFile(fileobj=buf, mode='wb', filename='', mtime=0) as gz:
        with tarfile.open(fileobj=gz, mode='w', format=tarfile.USTAR_FORMAT) as tar:
            for name in FILES:
                data = (HERE / name).read_bytes().replace(b'\r\n', b'\n')
                entry = tarfile.TarInfo(name)
                entry.size = len(data)
                tar.addfile(entry, io.BytesIO(data))
    data = buf.getvalue()
    digest = hashlib.sha256(data).hexdigest()
    if args.check:
        # Compare the member bytes so different zlib versions can validate the
        # committed archive. The catalog loader verifies the archive digest.
        with tarfile.open(ASSET, 'r:gz') as tar:
            if tar.getnames() != list(FILES) or any(
                tar.extractfile(name).read() != (HERE / name).read_bytes().replace(b'\r\n', b'\n') for name in FILES
            ):
                parser.exit(1, 'Rebuild the H20 launcher asset after editing its sources\n')
    else:
        ASSET.parent.mkdir(parents=True, exist_ok=True)
        ASSET.write_bytes(data)
        print(digest)


if __name__ == '__main__':
    main()
