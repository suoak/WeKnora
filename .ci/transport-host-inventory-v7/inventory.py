"""Public-tool inventory only. No services, users, credentials or runtime APIs."""
import hashlib,json,os,re,stat,subprocess,sys,zlib
from pathlib import Path
TOOLS={'python':'/usr/bin/python3','sshd':'/usr/sbin/sshd','keygen':'/usr/bin/ssh-keygen','sudo':'/usr/bin/sudo','shell':'/bin/sh','docker':'/usr/bin/docker','podman':'/usr/bin/podman','unshare':'/usr/bin/unshare','chroot':'/usr/sbin/chroot','bubblewrap':'/usr/bin/bwrap'}
REQUIRED=('python','sshd','keygen','sudo','shell')
MODULES=('paramiko','cryptography','bcrypt','nacl','cffi','six')
VERSION=re.compile(r'[A-Za-z0-9.+:~_-]{1,100}\Z')
ENV_KEYS=('WITNESS_REPOSITORY_ID','WITNESS_RUN_ID','WITNESS_ATTEMPT','WITNESS_SOURCE_SHA','WITNESS_IMAGE_OS','WITNESS_IMAGE_VERSION')
def digest(raw):return hashlib.sha256(raw).hexdigest()
def canonical(value):return json.dumps(value,sort_keys=True,separators=(',',':'),ensure_ascii=True).encode()
def package(path):
 tool=Path('/usr/bin/dpkg-query');unknown={'owner':'UNKNOWN','version':'UNKNOWN'}
 if not tool.is_file():return unknown
 env={'PATH':'/usr/bin:/bin','LANG':'C','LC_ALL':'C'}
 try:
  p=subprocess.run([str(tool),'-S',str(path)],capture_output=True,timeout=3,env=env)
  if p.returncode or p.stderr:return unknown
  owner=p.stdout.decode('ascii','strict').split(': ',1)[0]
  if not VERSION.fullmatch(owner):return unknown
  q=subprocess.run([str(tool),'-W','-f','${Version}',owner],capture_output=True,timeout=3,env=env);version=q.stdout.decode('ascii','strict')
  if q.returncode or q.stderr or not VERSION.fullmatch(version):return unknown
  return {'owner':owner,'version':version}
 except Exception:return unknown
def binary(path):
 p=Path(path)
 if not p.is_file():return {'state':'MISSING'}
 try:
  resolved=p.resolve(strict=True)
  if not str(resolved).startswith(('/usr/','/bin/','/sbin/')) or not stat.S_ISREG(resolved.stat().st_mode):return {'state':'PATH_UNTRUSTED'}
  if resolved.stat().st_size>128*1024*1024:return {'state':'HASH_LIMIT'}
  # No UID, GID, host/user identity or raw path is released.
  return {'state':'PRESENT','sha256':digest(resolved.read_bytes()),'resolved_basename':resolved.name,'setuid_bit':bool(resolved.stat().st_mode&stat.S_ISUID),'package':package(resolved)}
 except Exception:return {'state':'METADATA_UNKNOWN'}
def module(name):
 roots=[Path('/usr/lib/python3/dist-packages'),Path('/usr/local/lib/python'+str(sys.version_info.major)+'.'+str(sys.version_info.minor)+'/dist-packages')]
 candidates=[p for root in roots for p in (root/name,root/(name+'.py')) if p.exists()]
 if len(candidates)!=1:return {'state':'MISSING_OR_AMBIGUOUS','module_loaded':False}
 base=candidates[0];paths=[base] if base.is_file() else sorted(p for p in base.rglob('*') if p.is_file() and p.suffix in ('.py','.so'))
 if len(paths)>1024:return {'state':'HASH_LIMIT','module_loaded':False}
 records=[];total=0
 try:
  for p in paths:
   if p.is_symlink() or not str(p.resolve()).startswith(('/usr/lib/','/usr/local/lib/')):return {'state':'PATH_UNTRUSTED','module_loaded':False}
   raw=p.read_bytes();total+=len(raw)
   if total>32*1024*1024:return {'state':'HASH_LIMIT','module_loaded':False}
   records.append([p.name if base.is_file() else str(p.relative_to(base)),digest(raw)])
  # Package metadata is read, module code/__init__/.pth is never imported.
  return {'state':'PRESENT','files':len(records),'bytes':total,'closure_sha256':digest(canonical(records)),'package':package(paths[0]) if paths else {'owner':'UNKNOWN','version':'UNKNOWN'},'module_loaded':False}
 except Exception:return {'state':'METADATA_UNKNOWN','module_loaded':False}
def capabilities():
 out={'activation_test':'NOT_RUN','private_rootfs_launcher':'NOT_PROVEN'}
 try:
  s=Path('/proc/self/status').read_text(encoding='ascii')
  for key in ('CapEff','NoNewPrivs','Seccomp'):
   value=next((x.split(':',1)[1].strip() for x in s.splitlines() if x.startswith(key+':')),None)
   out[key]=int(value,16 if key=='CapEff' else 10) if value is not None else 'UNKNOWN'
  out['namespace_handles']={n:Path('/proc/self/ns/'+n).exists() for n in ('mnt','net','pid','user')}
  for key,path in [('userns_policy','/proc/sys/kernel/unprivileged_userns_clone'),('userns_capacity','/proc/sys/user/max_user_namespaces')]:
   p=Path(path);value=p.read_text(encoding='ascii').strip() if p.is_file() else ''
   out[key]=int(value) if value.isdecimal() else 'UNKNOWN'
  root=next((x for x in Path('/proc/self/mountinfo').read_text().splitlines() if x.split(' - ',1)[0].split()[4]=='/'),None)
  out['root_readonly']=bool(root and 'ro' in root.split(' - ',1)[0].split()[5].split(','))
 except Exception:out['metadata_state']='INCOMPLETE'
 return out
def fingerprint(value):return digest(canonical({'tools':value['tools'],'modules':value['modules'],'python':value['python'],'zlib':value['zlib']}))
def context_value(key):
 value=os.environ.get(key,'')
 if key in ('WITNESS_REPOSITORY_ID','WITNESS_RUN_ID','WITNESS_ATTEMPT'):return value if value.isdecimal() and 0<len(value)<=30 else 'UNKNOWN'
 if key=='WITNESS_SOURCE_SHA':return value if re.fullmatch('[0-9a-f]{40}',value) else 'UNKNOWN'
 return value if VERSION.fullmatch(value) else 'UNKNOWN'
def collect():
 result={'format':'PUBLIC_TOOL_INVENTORY_V7','collection':'COMPLETE','runtime_started':False,'service_or_daemon_contacted':False,'package_install':False,'credential_or_host_identity_read':False,'admission':'HOLD','source_receipt':'SELF_REPORT_REQUIRES_HOME_RUN_BINDING','context':{k:context_value(k) for k in ENV_KEYS},'python':'.'.join(map(str,sys.version_info[:3])),'zlib':{'compiled':zlib.ZLIB_VERSION,'runtime':zlib.ZLIB_RUNTIME_VERSION},'tools':{},'modules':{},'missing':[]}
 if not sys.platform.startswith('linux'):result['collection']='UNSUPPORTED_LOCAL_PLATFORM';result['missing']=['DEDICATED_LINUX'];return result
 for key,path in TOOLS.items():result['tools'][key]=binary(path)
 for name in MODULES:result['modules'][name]=module(name)
 for key in REQUIRED:
  v=result['tools'][key]
  if v.get('state')!='PRESENT' or v.get('package',{}).get('version')=='UNKNOWN':result['missing'].append('TOOL_OR_PACKAGE_'+key.upper())
 if result['modules']['paramiko']['state']!='PRESENT':result['missing'].append('PARAMIKO_NOT_CONFIRMED')
 result['isolation_capabilities']=capabilities();result['missing']+=['REVIEWED_PRIVATE_ROOTFS_NAMESPACE_LAUNCHER','CURRENT_INSTANCE_AND_LEASE_BINDING','CANCELLATION_AND_INDEPENDENT_CLEANUP_WITNESS']
 result['dependency_fingerprint']=fingerprint(result);return result
if __name__=='__main__':
 try:result=collect()
 except Exception:result={'format':'PUBLIC_TOOL_INVENTORY_V7','collection':'FAILED_CLOSED','reason':'PUBLIC_METADATA_UNKNOWN','admission':'HOLD'}
 print(json.dumps(result,separators=(',',':'),ensure_ascii=True))
 raise SystemExit(0 if result.get('collection')=='COMPLETE' else 2)
