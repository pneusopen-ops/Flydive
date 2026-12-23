"""Reconstruct a verified development build into a new directory."""
import argparse, bz2, hashlib, json, pathlib, struct, tempfile, zipfile, os, shutil
BASE='f6eee6dc823beb818876955c75da1c77380329d57a360ce3546d9312e1b77f86'
LIMIT=128*1024*1024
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
        x,y,z=[num(ctrl[ci+i:ci+i+8]) for i in (0,8,16)]; ci+=24
        if min(x,y)<0 or x+y==0 or len(out)+x+y>n or di+x>len(diff) or ei+y>len(extra): raise ValueError('invalid control')
        block=bytearray(diff[di:di+x])
        lo=max(0,-pos); hi=min(x,len(old)-pos)
        for i in range(lo,hi): block[i]=(block[i]+old[pos+i])&255
        out.extend(block); out.extend(extra[ei:ei+y]); pos+=x+z; di+=x; ei+=y
    if ci!=len(ctrl) or di!=len(diff) or ei!=len(extra): raise ValueError('unused patch data')
    return bytes(out)
def safe(name):
    p=pathlib.PurePosixPath(name)
    if not p.parts or p.is_absolute() or any(x in ('.','..') or ':' in x or '\\' in x or x.rstrip(' .')!=x or pathlib.PureWindowsPath(x).is_reserved() for x in p.parts): raise ValueError(name)
    return p
def main():
    a=argparse.ArgumentParser(); a.add_argument('baseline',type=pathlib.Path); a.add_argument('bundle',type=pathlib.Path); a.add_argument('destination',type=pathlib.Path); a.add_argument('--manifest-sha256',required=True); args=a.parse_args()
    if args.destination.exists(): raise ValueError('destination exists')
    if sha(args.baseline.read_bytes())!=BASE: raise ValueError('baseline mismatch')
    if args.bundle.stat().st_size>2*1024*1024: raise ValueError('bundle exceeds 2 MiB')
    with zipfile.ZipFile(args.baseline) as z:
        old={'/'.join(pathlib.PurePosixPath(i.filename).parts[1:]):z.read(i) for i in z.infolist() if not i.is_dir()}
    with zipfile.ZipFile(args.bundle) as z:
        if sum(i.file_size for i in z.infolist())>4*1024*1024: raise ValueError('bundle expansion limit')
        raw=z.read('report.json')
        if sha(raw)!=args.manifest_sha256.lower(): raise ValueError('manifest mismatch')
        rows=json.loads(raw)['files']; seen=set(); stage=pathlib.Path(tempfile.mkdtemp(prefix='flydive-stage-',dir=args.destination.parent))
        try:
            for r in rows:
                name=r['path']; rel=safe(name); key=name.casefold()
                if key in seen: raise ValueError('duplicate path')
                seen.add(key); before=old.get(name)
                if (sha(before) if before is not None else None)!=r['old_sha256']: raise ValueError('old hash '+name)
                mode=r['mode']
                if mode=='removed': continue
                if mode=='unchanged': after=before
                elif mode=='delta':
                    p=z.read(r['patch'])
                    if sha(p)!=r['patch_sha256']: raise ValueError('patch hash')
                    after=patch(before,p,r['target_bytes'])
                else: raise ValueError('unsupported mode '+mode)
                if sha(after)!=r['new_sha256']: raise ValueError('target hash '+name)
                target=stage.joinpath(*rel.parts); target.parent.mkdir(parents=True,exist_ok=True); target.write_bytes(after)
                print('VERIFIED',name,flush=True)
            if not set(x.casefold() for x in old)<=seen: raise ValueError('incomplete manifest')
            if args.destination.exists(): raise ValueError('destination exists')
            stage.rename(args.destination)
        finally:
            if stage.exists(): shutil.rmtree(stage)
    print('RECONSTRUCTION VERIFIED',args.destination)
if __name__=='__main__': main()
