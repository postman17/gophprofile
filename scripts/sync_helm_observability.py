#!/usr/bin/env python3
"""Bundle canonical observability files into Helm, or detect stale copies."""
import argparse
from pathlib import Path

root = Path(__file__).resolve().parents[1]
parser = argparse.ArgumentParser()
parser.add_argument('--check', action='store_true')
args = parser.parse_args()
source = root / 'deploy/observability'
destination = root / 'deploy/helm/gophprofile/files'
files = [(source / 'alerts.yml', destination / 'alerts.yml')]
files.extend((path, destination / 'dashboards' / path.name) for path in sorted((source / 'grafana/dashboards').glob('*.json')))
for original, bundled in files:
    if args.check:
        assert bundled.exists() and original.read_bytes() == bundled.read_bytes(), f'Stale bundle: {bundled}'
    else:
        bundled.parent.mkdir(parents=True, exist_ok=True)
        bundled.write_bytes(original.read_bytes())
print(f'{len(files)} Helm observability assets {"verified" if args.check else "updated"}')
