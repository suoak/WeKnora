"""Bounded cleanup of only ledgered, labeled synthetic containers."""
import json
import os
from pathlib import Path
import re
import subprocess
import sys

def cleanup(ledger):
    ledger=Path(ledger)
    if ledger.name!='owned-containers.txt' or ledger.parent.resolve()!=Path(os.environ['HOME']).resolve().parent:
        raise ValueError('CLEANUP_LEDGER_LOCATION_INVALID')
    summary={'removed':0,'already_absent':0,'unconfirmed':0}
    if not ledger.exists():
        return summary
    ids=ledger.read_text(encoding='ascii').splitlines()
    if len(ids)>5 or len(ids)!=len(set(ids)) or any(not re.fullmatch(r'[0-9a-f]{64}',cid) for cid in ids):
        raise ValueError('CLEANUP_LEDGER_INVALID')
    for cid in ids:
        try:
            r=subprocess.run(['docker','inspect',cid],capture_output=True,timeout=3,env=dict(os.environ))
            if r.returncode:
                # Only explicit absence is idempotent success. A daemon error or
                # timeout is unconfirmed; never print its raw text or identifiers.
                absent=rb'^(?:Error:\s*|Error response from daemon:\s*)No such (?:object|container):\s*'+cid.encode('ascii')+rb'\s*$'
                if re.fullmatch(absent,r.stderr):
                    summary['already_absent']+=1
                else:
                    summary['unconfirmed']+=1
                continue
            data=json.loads(r.stdout)
            if len(data)!=1 or data[0].get('Id')!=cid or data[0].get('Config',{}).get('Labels',{}).get('synthetic-pg-probe')!='1':
                summary['unconfirmed']+=1
                continue
            removed=subprocess.run(['docker','rm','-f',cid],capture_output=True,timeout=5,env=dict(os.environ))
            if removed.returncode:
                summary['unconfirmed']+=1
            else:
                summary['removed']+=1
        except Exception:
            summary['unconfirmed']+=1
    return summary

if __name__=='__main__':
    try:
        allowed={'PATH','HOME','DOCKER_CONFIG','TMPDIR','PYTHONDONTWRITEBYTECODE','LC_CTYPE'}
        if set(os.environ)-allowed:
            raise ValueError('UNCLEAN_CLEANUP_ENV')
        result=cleanup(sys.argv[1])
        print('OWNED_CLEANUP_EVIDENCE='+json.dumps(result,sort_keys=True))
        raise SystemExit(0 if result['unconfirmed']==0 else 1)
    except Exception:
        print('OWNED_CLEANUP_FAILED',file=sys.stderr)
        raise SystemExit(1)
