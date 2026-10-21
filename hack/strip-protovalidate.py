#!/usr/bin/env python3
"""strip-protovalidate.py IN OUT HEADER: copy a .proto without its protovalidate annotations.

protovalidate (buf.validate) needs buf's import, which plain protoc doesn't have. Removing the
annotations leaves every message, field number and enum untouched, so the wire format is identical.
Removes: the buf/validate import; `(buf.validate....) = ...` entries inside field options
`[...]` (dropping the brackets when nothing else is left); and `option (buf.validate....) = ...;`
statements. Values can be scalars or nested `{...}` literals over several lines.
"""
import re, sys

src, dst, header = sys.argv[1], sys.argv[2], sys.argv[3]
text = open(src).read()
text = re.sub(r'^import "buf/validate/validate\.proto";\n', '', text, flags=re.M)

def skip_value(s, i):
    """Index just past the option value starting at s[i] (after '=' and spaces)."""
    if s[i] == '{':
        depth = 0
        while True:
            c = s[i]
            if c == '"':
                i = s.index('"', i + 1) + 1
                continue
            if c == '{': depth += 1
            elif c == '}':
                depth -= 1
                if depth == 0: return i + 1
            i += 1
    if s[i] == '"':
        return s.index('"', i + 1) + 1
    m = re.match(r'[^,\];\n]+', s[i:])
    return i + m.end()

out, i = [], 0
pat = re.compile(r'(option\s+)?\(buf\.validate\.[A-Za-z_.]+\)(\.[A-Za-z0-9_.]+)?\s*=\s*')
while True:
    m = pat.search(text, i)
    if not m:
        out.append(text[i:]); break
    end = skip_value(text, m.end())
    if m.group(1):
        end = text.index(';', end) + 1
        start = m.start()
    else:
        start = m.start()
        rest = text[end:]
        if rest.lstrip().startswith(','):
            end += rest.index(',') + 1
        else:
            before = text[:start].rstrip()
            if before.endswith(','):
                start = len(before) - 1
    out.append(text[i:start]); i = end
text = ''.join(out)
text = re.sub(r'\s*\[\s*\]', '', text)        # field options left empty
text = re.sub(r'\n[ \t]+\n', '\n\n', text)
open(dst, 'w').write(header + text)
