import re, os

SCHEMA='/workspace/development/ceraa/third_party/gotd-schema/telegram-trim.tl'
OUT='/workspace/gotmp/telegram-deep2.tl'
CERAA='/workspace/development/ceraa'
GOTD='/workspace/gotmp/tdsrc/github.com/gotd/td@v0.163.0'
SKIP_CERAA=['/.git','/vendor/','/third_party/','/dist/','/launch-video/','/site/','/bin/']
builtin={'int','long','int256','int128','double','bytes','string','true','#','X','Type','Hash','Natural','Bool'}
linked=set(open('/workspace/gotmp/linked_pkgs.txt').read().split())
def pkg_ok(dp):
    return dp[len(GOTD):].replace('/','.') in linked

def refs_from_args(args):
    out=[]
    for tok in args.split():
        if re.match(r'^flags[0-9]*#$',tok): continue
        if ':' in tok: tok=tok.split(':',1)[1]
        tok=re.sub(r'^flags[0-9]*\.[0-9]+\?','',tok)
        while True:
            m=re.search(r'[Vv]ector<([^<>]+)>',tok)
            if not m: break
            out.append(m.group(1)); tok=tok[:m.start()]+m.group(1)+tok[m.end():]
        tok=re.sub(r'flags[0-9]*\.[0-9]+\?','',tok).strip('%!').strip('#')
        if tok and tok!='true': out.append(tok)
    return out
def refs_of(args,res): return refs_from_args(args)+refs_from_args(res)

pat=re.compile(r'\.(\w+)\(')
referenced=set(); tgrefs=set()
def walk(root, skips):
    for dp,_,fns in os.walk(root):
        if any(s in dp for s in skips): continue
        if root==GOTD and not pkg_ok(dp): continue
        for fn in fns:
            if not fn.endswith('.go') or fn.endswith('_test.go'): continue
            text=open(os.path.join(dp,fn),errors='ignore').read()
            for mm in pat.finditer(text): referenced.add(mm.group(1))
            for mm in re.finditer(r'tg\.([A-Z]\w+)',text): tgrefs.add(mm.group(1))
walk(CERAA, SKIP_CERAA); walk(GOTD, [])
print('referenced method names:',len(referenced),' tg type refs:',len(tgrefs))

lines=open(SCHEMA).read().splitlines()
defs=[]; section='types'
for i,l in enumerate(lines):
    s=l.strip()
    m=re.match(r'^---(\w+)---$',s)
    if m: section=m.group(1); defs.append(('meta',None,None,section,i)); continue
    mm=re.match(r'^(?:!)?([a-zA-Z0-9_.]+)(#[0-9a-fA-F]+)?\s*(.*?)\s*=\s*(.+?);(?:\s*//.*)?$',s)
    if not mm: defs.append(('meta',None,None,section,i)); continue
    defs.append(('def',mm.group(1),(mm.group(3),mm.group(4)),section,i))

def nsform(name):
    if '.' in name:
        ns, tail = name.split('.',1)
        return ns[:1].upper()+ns[1:]+tail[:1].upper()+tail[1:]
    return name[:1].upper()+name[1:]

funcs=[d for d in defs if d[0]=='def' and d[3]=='functions']
print('functions:',len(funcs))
drop_fns=set(d[1] for d in funcs if nsform(d[1]).lower() not in {r.lower() for r in referenced})
keptfns=[d[1] for d in funcs if d[1] not in drop_fns]
print('kept functions:',len(keptfns))
for f in sorted(keptfns): print('   ',f)

alive=dict((d[1],True) for d in defs if d[0]=='def' and d[1] not in drop_fns)
needed=set(); changed=True
while changed:
    changed=False
    for d in defs:
        if d[0]!='def' or d[1] not in alive: continue
        for t in refs_of(*d[2]):
            if t in builtin or t.startswith('flags'): continue
            if t in needed: continue
            needed.add(t); changed=True
    for d in defs:
        if d[0]!='def' or d[1] in alive: continue
        goname=d[1][:1].upper()+d[1][1:]
        if d[2][1].strip() in needed or goname in tgrefs:
            alive[d[1]]=True; changed=True
print('needed classes:',len(needed))

removed=set(drop_fns)
for d in defs:
    if d[0]=='def' and d[1] not in alive:
        removed.add(d[1])
print('cascade removed:',len(removed))

changed=True
while changed:
    changed=False
    al=[d for d in defs if d[0]=='def' and d[1] not in removed]
    have=set(d[2][1].strip() for d in al)
    need=set()
    for d in al:
        for t in refs_of(*d[2]):
            if t in builtin or t.startswith('flags'): continue
            need.add(t)
    missing=need-have
    if missing:
        for d in defs:
            if d[0]=='def' and d[1] in removed and d[2][1].strip() in missing:
                removed.discard(d[1]); changed=True
print('final removed:',len(removed))

out=[]; pending=[]
for d in defs:
    i=d[4]; l=lines[i]
    if d[0]=='meta':
        if l.strip().startswith('//'): pending.append(l)
        else: out.append(l); pending=[]
        continue
    if d[1] in removed:
        pending=[]; continue
    out.extend(pending); pending=[]; out.append(l)
out.extend(pending)
open(OUT,'w').write('\n'.join(out)+'\n')
kept=sum(1 for d in defs if d[0]=='def' and d[1] not in removed)
print('kept defs:',kept,'of',sum(1 for d in defs if d[0]=='def'))
