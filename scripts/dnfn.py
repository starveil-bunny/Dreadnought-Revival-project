#!/usr/bin/env python3
"""dn fn: print C/C++ functions by name, or an outline, from one big source file.

Agents read battle-server-mod/src/dn_host_loadout.cpp (20k lines) through
~1,000 `sed -n A,Bp` slices in two weeks, guessing ranges and re-slicing when
a function ran past the guess. This prints whole definitions instead.

  dnfn.py NAME [--file F]          every top-level definition whose name is NAME
  dnfn.py --list [RX] [--file F]   definitions (line, length, signature)

A definition is a line at column 0 that names NAME( and is followed by a {
before any ; -- functions, plus struct/class/enum/namespace blocks by name.
Bodies end at the matching brace (braces in strings/comments are skipped).
"""
import argparse, re, sys

def blocks(lines):
    """Yield (start, end, head) for top-level brace blocks, 0-based inclusive."""
    depth, start, i, n = 0, None, 0, len(lines)
    in_block_comment = False
    for i, raw in enumerate(lines):
        line, j, out = raw, 0, []
        # strip strings, chars and comments so their braces don't count
        while j < len(line):
            c = line[j]
            if in_block_comment:
                if line.startswith('*/', j): in_block_comment = False; j += 2
                else: j += 1
                continue
            if line.startswith('//', j): break
            if line.startswith('/*', j): in_block_comment = True; j += 2; continue
            if c in '"\'':
                q = c; j += 1
                while j < len(line) and line[j] != q:
                    j += 2 if line[j] == '\\' else 1
                j += 1; continue
            out.append(c); j += 1
        code = ''.join(out)
        for c in code:
            if c == '{':
                if depth == 0:
                    # head = this line back to the previous blank/;/}/# line
                    h = i
                    while h > 0 and lines[h-1].strip() and not re.match(r'\s*(#|//|}|.*;\s*$)', lines[h-1]): h -= 1
                    start = h
                depth += 1
            elif c == '}':
                depth -= 1
                if depth == 0 and start is not None:
                    yield start, i, ' '.join(l.strip() for l in lines[start:i+1][:6]).split('{')[0].strip()
                    start = None
                depth = max(depth, 0)

def name_of(head):
    m = re.search(r'(?:struct|class|enum(?:\s+class)?|namespace|union)\s+(\w+)', head)
    if m and '(' not in head.split(m.group(1))[0]: return m.group(1)
    m = re.search(r'([\w:~]+)\s*\([^()]*(?:\([^()]*\)[^()]*)*\)\s*(?:const\s*)?(?:noexcept\s*)?(?:->\s*[\w:<>*& ]+)?\s*$', head)
    return m.group(1).split('::')[-1] if m else None

def main():
    ap = argparse.ArgumentParser()
    ap.add_argument('name', nargs='?')
    ap.add_argument('--list', nargs='?', const='', default=None, metavar='RX')
    ap.add_argument('--file'); ap.add_argument('--default')
    ap.add_argument('--max', type=int, default=400, help='max lines printed per definition')
    a = ap.parse_args()
    f = a.file or a.default
    lines = open(f, errors='replace').read().split('\n')
    defs = [(s, e, h, name_of(h)) for s, e, h in blocks(lines)]
    if a.list is not None:
        rx = re.compile(a.list) if a.list else None
        for s, e, h, nm in defs:
            if nm and (not rx or rx.search(h)):
                print(f'{s+1:6} {e-s+1:5}  {h[:150]}')
        return
    if not a.name: sys.exit('usage: dn fn NAME [--file F] | dn fn --list [RX]')
    hits = [d for d in defs if d[3] == a.name]
    if not hits:
        near = sorted({d[3] for d in defs if d[3] and a.name.lower() in d[3].lower()})
        sys.exit(f'{a.name}: no definition in {f}' + (f'; similar: {" ".join(near[:15])}' if near else ''))
    for s, e, h, nm in hits:
        print(f'== {f}:{s+1}-{e+1}')
        for k in range(s, min(e+1, s+a.max)):
            print(f'{k+1:6}  {lines[k]}')
        if e+1 > s+a.max: print(f'   ... {e+1-s-a.max} more lines (--max)')

main()
