"""Reconstruct a complete verified development app folder without changing baseline ZIP."""
import argparse, bz2, hashlib, json, pathlib, struct, tempfile, zipfile, shutil, stat
BASE='f6eee6dc823beb818876955c75da1c77380329d57a360ce3546d9312e1b77f86'
LIMIT=128*1024*1024
BASE_TOTAL_LIMIT=512*1024*1024
BUNDLE_LIMIT=2*1024*1024
BUNDLE_EXPANDED_LIMIT=4*1024*1024

def sha(b): return hashlib.sha256(b).hexdigest()
def num(b):
    if len(b)!=8: raise ValueError('truncated integer')
    n=int.from_bytes(b,'little')
    return -(n&((1<<63)-1)) if n>>63 else n
def unpack(b,limit):
    d=bz2.BZ2Decompressor()
    r=d.decompress(b,max_length=limit+1)
    if len(r)>limit or not d.eof or d.unused_data: raise ValueError('invalid compressed block')
    return r
def patch(old,p,size):
    if p[:8]!=b'BSDIFF40' or len(p)<32: raise ValueError('invalid header')
    c,d,n=[num(p[i:i+8]) for i in (8,16,24)]
    if min(c,d,n)<0 or n!=size or n>LIMIT or 32+c+d>len(p): raise ValueError('invalid lengths')
    ctrl=unpack(p[32:32+c],LIMIT); diff=unpack(p[32+c:32+c+d],n); extra=unpack(p[32+c+d:],n)
    out=bytearray(); pos=ci=di=ei=0
    while len(out)<n:
        if ci+24>len(ctrl): raise ValueError('truncated controls')
        x,y,z=[num(ctrl[ci+i:ci+i+8]) for i in (0,8,16)]; ci+=24
        if min(x,y)<0 or x+y==0 or len(out)+x+y>n or di+x>len(diff) or ei+y>len(extra): raise ValueError('invalid control')
        block=bytearray(diff[di:di+x]); lo=max(0,-pos); hi=min(x,len(old)-pos)
        for i in range(lo,hi): block[i]=(block[i]+old[pos+i])&255
        out.extend(block); out.extend(extra[ei:ei+y]); pos+=x+z; di+=x; ei+=y
    if ci!=len(ctrl) or di!=len(diff) or ei!=len(extra): raise ValueError('unused patch data')
    return bytes(out)
def safe(name):
    p=pathlib.PurePosixPath(name)
    if not p.parts or p.is_absolute() or any(x in ('.','..') or ':' in x or '\\\\' in x or x.rstrip(' .')!=x or pathlib.PureWindowsPath(x).is_reserved() for x in p.parts): raise ValueError('unsafe path: '+name)
    return p
def regular(info):
    mode=(info.external_attr>>16)&0xffff
    kind=stat.S_IFMT(mode)
    if kind not in (0,stat.S_IFREG,stat.S_IFDIR): raise ValueError('non-regular archive entry: '+info.filename)
def read_zip_files(z, strip_root=False, total_limit=BASE_TOTAL_LIMIT):
    infos=z.infolist(); result={}; total=0; seen=set(); roots=set()
    for i in infos:
        regular(i)
        if i.is_dir(): continue
        p=safe(i.filename)
        if strip_root:
            if len(p.parts)<2: raise ValueError('unexpected baseline layout')
            roots.add(p.parts[0]); name='/'.join(p.parts[1:])
        else: name=i.filename
        safe(name); key=name.casefold()
        if key in seen: raise ValueError('duplicate/case-colliding archive path '+name)
        seen.add(key); total+=i.file_size
        if total>total_limit: raise ValueError('archive expanded size limit')
        result[name]=z.read(i)
    if strip_root and len(roots)!=1: raise ValueError('baseline must contain one top-level folder')
    return result

def main():
    a=argparse.ArgumentParser()
    a.add_argument('baseline',type=pathlib.Path); a.add_argument('bundle',type=pathlib.Path); a.add_argument('destination',type=pathlib.Path)
    a.add_argument('--manifest-sha256',required=True); args=a.parse_args()
    if args.destination.exists(): raise ValueError('destination exists')
    if sha(args.baseline.read_bytes())!=BASE: raise ValueError('baseline mismatch')
    if args.bundle.stat().st_size>BUNDLE_LIMIT: raise ValueError('bundle exceeds 2 MiB')
    with zipfile.ZipFile(args.baseline) as bz:
        old=read_zip_files(bz,True)
    with zipfile.ZipFile(args.bundle) as z:
        bundle=read_zip_files(z,False,BUNDLE_EXPANDED_LIMIT)
        raw=bundle.get('report.json')
        if raw is None or sha(raw)!=args.manifest_sha256.lower(): raise ValueError('manifest mismatch')
        report=json.loads(raw); rows=report['files']
        expected={r['path'] for r in rows}
        if len(expected)!=len(rows) or set(old)-expected: raise ValueError('incomplete or duplicate manifest')
        listed={'report.json'}
        changed=[r['path'] for r in rows if r['mode'] in ('delta','new')]
        if any(r['mode']=='removed' for r in rows): raise ValueError('removals need an explicit migration')
        for r in rows:
            name=r['path']; safe(name); before=old.get(name)
            if (sha(before) if before is not None else None)!=r['old_sha256']: raise ValueError('old hash '+name)
            mode=r['mode']
            if mode=='unchanged': after=before
            elif mode=='delta':
                pn=r.get('patch')
                if not pn or pn not in bundle: raise ValueError('missing patch '+name)
                listed.add(pn); p=bundle[pn]
                if sha(p)!=r['patch_sha256']: raise ValueError('patch hash '+name)
                after=patch(before,p,r['target_bytes'])
            elif mode=='new':
                raise ValueError('new files require payload support, refusing partial reconstruction')
            else: raise ValueError('unsupported mode '+mode)
            if after is None or sha(after)!=r['new_sha256']: raise ValueError('target hash '+name)
            r['_content']=after
        if set(bundle)!=listed: raise ValueError('unlisted bundle entries')
    args.destination.parent.mkdir(parents=True,exist_ok=True)
    stage=pathlib.Path(tempfile.mkdtemp(prefix='flydive-stage-',dir=args.destination.parent))
    try:
        for r in rows:
            target=stage.joinpath(*safe(r['path']).parts); target.parent.mkdir(parents=True,exist_ok=True)
            target.write_bytes(r['_content'])
        if args.destination.exists(): raise ValueError('destination exists')
        stage.rename(args.destination)
    finally:
        if stage.exists(): shutil.rmtree(stage)
    print('RECONSTRUCTION VERIFIED',args.destination)
    print('FILES',len(rows),'PATCHED',sum(r['mode']=='delta' for r in rows))
if __name__=='__main__': main()
