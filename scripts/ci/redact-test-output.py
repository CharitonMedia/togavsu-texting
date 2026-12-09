#!/usr/bin/env python3
"""Keep generated context/agent credentials out of persisted test output."""
import json
import re
import sys


def redact(line):
    line = re.sub(r'(data-context="|name="context" value=")[^"]*', r'\1[redacted]', line)
    line = re.sub(r'(context=)[^&\s"<>]+', r'\1[redacted]', line)
    line = re.sub(r'eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)?', '[redacted]', line)
    return line


for line in sys.stdin:
    try:
        event = json.loads(line)
    except ValueError:
        sys.stdout.write(redact(line))
        continue
    if isinstance(event, dict) and isinstance(event.get('Output'), str):
        event['Output'] = redact(event['Output'])
    sys.stdout.write(json.dumps(event) + '\n')
