#!/usr/bin/env python3
"""Check that UI production packages depend only on transport and DTOs."""
from pathlib import Path
import re
import sys
root = Path(__file__).resolve().parents[1]
allowed = {'teda/internal/uiprotocol', 'teda/internal/uiclient'}
failures = []
for package in ('tui', 'uiclient', 'uiprotocol'):
    for path in (root / 'internal' / package).glob('*.go'):
        if path.name.endswith('_test.go'):
            continue
        source = path.read_text()
        for name in re.findall(r'"(teda/internal/[^\"]+)"', source):
            if name not in allowed:
                failures.append(f'{path.relative_to(root)} imports {name}')
        if package == 'tui' and re.search(r'\bos\.(Open|OpenFile|ReadFile|ReadDir|Stat|Getenv|LookupEnv)\s*\(', source):
            failures.append(f'{path.relative_to(root)} accesses host data directly')
for failure in failures:
    print(failure)
print('UI JSON boundary: ' + ('FAIL' if failures else 'PASS'))
sys.exit(bool(failures))
