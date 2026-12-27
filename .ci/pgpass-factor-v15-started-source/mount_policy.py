"""Combine exact Docker declarations, kernel mount fields and effective metadata."""
import re
import stat
import json

DEVICES={'/dev/null':259,'/dev/zero':261,'/dev/full':263,'/dev/random':264,
 '/dev/urandom':265,'/dev/tty':1280,'/dev/console':1281}
ROOT_FS=frozenset(('overlay','fuse.overlayfs','ext4','xfs','btrfs'))

def parse(raw,guard):
    guard.stage('FIXTURE_EFFECTIVE_POLICY')
    if not isinstance(raw,bytes) or not raw or len(raw)>131072:guard.fail('MOUNTINFO_INVALID')
    try:lines=raw.decode('ascii').splitlines()
    except UnicodeError:guard.fail('MOUNTINFO_INVALID')
    rows={};ids=set()
    for line in lines:
        f=line.split();sep=f.index('-') if '-' in f else -1
        if sep<6 or len(f)!=sep+4 or not f[0].isdigit() or not f[1].isdigit() or f[0] in ids:guard.fail('MOUNTINFO_INVALID')
        ids.add(f[0]);root,dest=guard.unescape(f[3]),guard.unescape(f[4]);opts=set(f[5].split(','))
        if not root.startswith('/') or not dest.startswith('/') or dest in rows or not({'ro','rw'}&opts) or {'ro','rw'}<=opts:guard.fail('MOUNTINFO_INVALID')
        rows[dest]={'root':root,'opts':opts,'fs':f[sep+1]}
    return rows

def allowed(rows,inspection,socket,guard):
    if socket not in ('/var/run/postgresql','/run/postgresql'):guard.fail('FIXTURE_EFFECTIVE_POLICY_FAILED')
    h=inspection['HostConfig'];masks=set(h.get('MaskedPaths') or []);readonly=set(h.get('ReadonlyPaths') or [])
    if not masks<=guard.MASKED|guard.READONLY_PROC or not readonly<=guard.MASKED|guard.READONLY_PROC:guard.fail('RUNTIME_DECLARATION_UNKNOWN')
    tmpfs=(set(guard.TMPFS)-{'/var/run/postgresql'})|{socket}
    for dest in rows:
        if dest in tmpfs or dest in guard.SYSTEM or dest in guard.NETWORK_FILES or dest in masks|readonly or dest in DEVICES:continue
        if dest.startswith('/sys/fs/cgroup/') and all(re.fullmatch('[a-zA-Z0-9_,=.-]{1,64}',p) and p not in ('.','..') for p in dest[len('/sys/fs/cgroup/'):].split('/')):continue
        guard.fail('RUNTIME_MOUNT_TARGET_UNKNOWN')
    if not tmpfs<=rows.keys() or not set(guard.SYSTEM)<=rows.keys() or not guard.NETWORK_FILES<=rows.keys():guard.fail('FIXTURE_EFFECTIVE_POLICY_FAILED')
    return tmpfs,masks,readonly

SOURCE_REASONS=(
 'SOURCE_INSPECT_ID_INVALID','SOURCE_PATH_TYPE_INVALID','SOURCE_PATH_NOT_ABSOLUTE',
 'SOURCE_CID_FILENAME_MISMATCH','SOURCE_PATH_TRAVERSAL','SOURCE_ROOT_PATH_MISMATCH',
 'SOURCE_FS_UNAPPROVED','SOURCE_NOT_REGULAR_FILE','SOURCE_UID_NOT_ROOT','SOURCE_GID_NOT_ROOT',
 'SOURCE_MULTIPLE_LINKS','SOURCE_SYMLINK','SOURCE_MODE_UNSAFE','SOURCE_SIZE_UNBOUNDED','SOURCE_NONROOT_KERNEL_WRITABLE')
GENERATED_CLASSES={'/etc/resolv.conf':'GENERATED_DNS','/etc/hostname':'GENERATED_HOSTNAME','/etc/hosts':'GENERATED_HOSTS'}

def source_checks(source,cid,filename,row,a,b):
    is_string=isinstance(source,str)
    suffix='/'+cid+'/'+filename
    return {
      'SOURCE_PATH_TYPE_INVALID':is_string,
      'SOURCE_PATH_NOT_ABSOLUTE':is_string and source.startswith('/'),
      'SOURCE_CID_FILENAME_MISMATCH':is_string and source.endswith(suffix),
      'SOURCE_PATH_TRAVERSAL':is_string and '/..' not in source,
      'SOURCE_ROOT_PATH_MISMATCH':row['root']==source,
      'SOURCE_FS_UNAPPROVED':row['fs'] in ROOT_FS,
      'SOURCE_NOT_REGULAR_FILE':stat.S_ISREG(a['mode']),
      'SOURCE_UID_NOT_ROOT':a['uid']==0,
      'SOURCE_GID_NOT_ROOT':a['gid']==0,
      'SOURCE_MULTIPLE_LINKS':a['nlink']==1,
      'SOURCE_SYMLINK':not a['symlink'],
      'SOURCE_MODE_UNSAFE':a['mode']&0o133==0,
      'SOURCE_SIZE_UNBOUNDED':0<=a['size']<=65536,
      'SOURCE_NONROOT_KERNEL_WRITABLE':b['writable']==0}

def require_source(source,cid,dest,row,a,b,guard):
    checks=source_checks(source,cid,dest.rsplit('/',1)[1],row,a,b)
    failed=next((k for k,v in checks.items() if not v),'NONE')
    suffix='/'+cid+'/'+dest.rsplit('/',1)[1]
    relation=('EXACT_DECLARED_PATH' if checks['SOURCE_ROOT_PATH_MISMATCH'] else
      'OWNED_SUFFIX_ONLY_UNPROVEN' if checks['SOURCE_CID_FILENAME_MISMATCH'] and row['root'].endswith(suffix) else 'UNKNOWN_UNPROVEN')
    print('SOURCE_POLICY_EVIDENCE='+json.dumps({'object_class':GENERATED_CLASSES[dest],
      'checks':{k:bool(v) for k,v in checks.items()},'first_reject_reason':failed,'path_relation':relation,
      'policy_relaxed':False},sort_keys=True))
    if failed!='NONE':guard.fail(failed)

def evaluate(raw,socket,inspection,metadata,guard):
    if inspection is None or metadata is None:guard.fail('RUNTIME_PROOF_REQUIRED')
    rows=parse(raw,guard);tmpfs,masks,readonly=allowed(rows,inspection,socket,guard)
    cid=inspection.get('Id',inspection.get('ID',''))
    if not re.fullmatch('[0-9a-f]{64}',cid):
        print('SOURCE_POLICY_EVIDENCE='+json.dumps({'object_class':'CONTAINER_INSPECTION','checks':{'id_shape_valid':False},'first_reject_reason':'SOURCE_INSPECT_ID_INVALID','policy_relaxed':False},sort_keys=True))
        guard.fail('SOURCE_INSPECT_ID_INVALID')
    sources={'/etc/resolv.conf':inspection.get('ResolvConfPath'),'/etc/hostname':inspection.get('HostnamePath'),'/etc/hosts':inspection.get('HostsPath')}
    generated_rw=0
    for dest,row in rows.items():
        try:a=metadata['root'][dest];b=metadata['postgres'][dest]
        except (KeyError,TypeError):guard.fail('RUNTIME_METADATA_INVALID')
        # Identity/type evidence must agree across the two effective-user observations.
        if any(a[k]!=b[k] for k in ('mode','uid','gid','nlink','rdev','size','symlink')) or any(a[k] not in (0,1) or b[k] not in (0,1) for k in ('writable','symlink')):guard.fail('RUNTIME_METADATA_INVALID')
        fs,root,opts=row['fs'],row['root'],row['opts']
        if dest in tmpfs:
            if not(fs=='tmpfs' and root=='/' and {'rw','nosuid','nodev'}<=opts and stat.S_ISDIR(a['mode'])
                   and not a['symlink'] and a['writable']==1 and (dest=='/root' or b['writable']==1)
                   and (dest!='/root' or b['writable']==0) and (dest!='/tmp' or 'noexec' not in opts)):guard.fail('FIXTURE_EFFECTIVE_POLICY_FAILED')
        elif dest in guard.NETWORK_FILES:
            source=sources[dest]
            require_source(source,cid,dest,row,a,b,guard)
            if 'rw' in opts:generated_rw+=1
            elif a['writable'] or b['writable']:guard.fail('RUNTIME_PERMISSION_MISMATCH')
        elif dest in DEVICES:
            if not(fs in ('tmpfs','devtmpfs') and stat.S_ISCHR(a['mode']) and a['rdev']==DEVICES[dest]):guard.fail('RUNTIME_DEVICE_UNCONFIRMED')
        elif dest in masks:
            null_device=stat.S_ISCHR(a['mode']) and a['rdev']==259 and fs in ('tmpfs','devtmpfs')
            empty=(a['entries']==0 and b['entries']==0)
            inaccessible=(a['entries']==-2 and b['entries']==-2 and a['mode']&0o555==0 and not a['writable'] and not b['writable'])
            empty_directory=stat.S_ISDIR(a['mode']) and fs=='tmpfs' and 'ro' in opts and (empty or inaccessible)
            if not(null_device or empty_directory):guard.fail('RUNTIME_MASK_UNCONFIRMED')
        elif dest in readonly:
            if fs not in ('proc','tmpfs','devtmpfs') or 'ro' not in opts or a['writable'] or b['writable']:guard.fail('RUNTIME_PERMISSION_MISMATCH')
        elif dest=='/':
            if fs not in ROOT_FS or 'ro' not in opts or a['writable'] or b['writable']:guard.fail('RUNTIME_PERMISSION_MISMATCH')
        elif dest.startswith('/sys/fs/cgroup'):
            if fs not in ('cgroup','cgroup2','tmpfs') or 'ro' not in opts or a['writable'] or b['writable']:guard.fail('RUNTIME_PERMISSION_MISMATCH')
        elif dest in ('/sys',):
            if fs!='sysfs' or 'ro' not in opts or a['writable'] or b['writable']:guard.fail('RUNTIME_PERMISSION_MISMATCH')
        else:
            expected=guard.SYSTEM[dest][0]
            if fs!=expected:guard.fail('FIXTURE_EFFECTIVE_POLICY_FAILED')
    guard.STATE['last_confirmed_stage']='FIXTURE_EFFECTIVE_POLICY'
    return {'effective_tmpfs_verified':5,'effective_root_read_only':True,'unapproved_mounts':0,
      'docker_owned_generated_files':3,'docker_owned_generated_files_rw':generated_rw,
      'effective_permissions_both_users':True,'declared_no_user_host_bind':True}
