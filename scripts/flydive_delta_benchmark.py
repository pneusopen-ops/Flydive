"""Cloud-only delta benchmark. No local installation or update."""
import hashlib, json, pathlib, zipfile, sys
import bsdiff4
def sha(b): return hashlib.sha256(b).hexdigest()
def files(path):
    with zipfile.ZipFile(path) as z:
        result={}
        for n in z.namelist():
            if n.endswith('/'): continue
            parts=pathlib.PurePosixPath(n).parts
            if len(parts)<2 or '..' in parts or parts[0]=='/': raise ValueError(n)
            key='/'.join(parts[1:])
            if key in result: raise ValueError(key)
            result[key]=z.read(n)
        return result
old,new=map(files,sys.argv[1:3])
out=pathlib.Path(sys.argv[3]); out.mkdir(exist_ok=False)
rows=[]
for name in sorted(old.keys()|new.keys()):
    a,b=old.get(name),new.get(name)
    row={'path':name,'old_sha256':sha(a) if a is not None else None,'new_sha256':sha(b) if b is not None else None}
    if a==b: row.update(mode='unchanged',bytes=0)
    elif b is None: row.update(mode='removed',bytes=0)
    elif a is None: row.update(mode='new',bytes=len(b))
    else:
        p=bsdiff4.diff(a,b)
        if bsdiff4.patch(a,p)!=b: raise RuntimeError(name)
        row.update(mode='delta',bytes=len(p),target_bytes=len(b))
        (out/(str(len(rows))+'.bsdiff')).write_bytes(p)
        row['patch']=str(len(rows))+'.bsdiff'
        row['patch_sha256']=sha(p)
    rows.append(row)
report={'files':rows,'delta_bytes':sum(r['bytes'] for r in rows),'note':'Benchmark only; not an installable update. New files counted uncompressed.'}
(out/'report.json').write_text(json.dumps(report,indent=2))
print(json.dumps(report,indent=2))
