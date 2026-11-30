"""N review-only existing-log reader. Never invoked by tests; no SSH or DB client.
Only explicit --execute-existing-log-read enables two bounded local docker reads.
Raw records live only in bounded memory. Output is fixed enums/counts/hash.
"""
import argparse
import collections
import hashlib
import json
import re
import subprocess
import threading

SINCE='2026-11-30T00:42:22Z'
UNTIL='2026-11-30T00:42:48Z'
TRACES={'9745d45501e2cab4fc2192ba1e2f6be017e80eeeeecd526425f3e03224f23095': 'I13', '4d29838d1488976d3f02f82cbe46f8b514e9200569ad58740dcc595285a9af26': 'I14'}
BYTE_CAP=2*1024*1024
LINE_CAP=20000
STATES=set('57014 25P02 40001 40P01 08000 08003 08006 57P01 53300 53200 53100 54000 54001 XX000 XX001 22023 22P02 42601 42P01 42703'.split())
STAGES=set('unknown authentication scope_resolution metadata_query metadata_hydration candidate_retrieval canonical_candidate source_verification final_authorization final_publication output_projection document_read wiki_retrieval tool_execution transport'.split())
CAUSES=set('unknown_execution_error permission_denied key_invalid user_inactive source_proof_failed metadata_missing dependency_unavailable database_query_failed connection_wait context_canceled request_deadline stream_interrupted execution_budget_exhausted candidate_rejected output_rejected invalid_arguments internal_panic'.split())

def sqlstate(value):
 if not isinstance(value,str) or not re.fullmatch('[A-Z0-9]{5}',value):return 'UNKNOWN'
 return value if value in STATES else 'OTHER_SQLSTATE'

def category(state,message):
 if state=='57014':
  # Only recognized structured server message, never STATEMENT/DETAIL/raw text.
  if message=='canceling statement due to statement timeout':return 'SERVER_STATEMENT_TIMEOUT_EXPLICIT'
  if message=='canceling statement due to user request':return 'SERVER_USER_CANCEL_EXPLICIT'
  return 'SERVER_CANCEL_UNSPECIFIED'
 if state=='25P02':return 'TRANSACTION_ABORTED'
 if state in {'40001','40P01'}:return 'SERIALIZATION_OR_DEADLOCK'
 if state in {'08000','08003','08006','57P01'}:return 'CONNECTION_FAILURE'
 if state in {'53300','53200','53100','54000','54001'}:return 'CAPACITY_OR_RESOURCE_FAILURE'
 if state in {'22023','22P02','42601','42P01','42703'}:return 'QUERY_SYNTAX_OR_INPUT'
 if state in {'XX000','XX001'}:return 'INTERNAL_DB_ERROR'
 return 'OPAQUE_OR_UNPARSEABLE' if state=='UNKNOWN' else 'OTHER_TYPED_DB'

def reduce_bytes(source,raw,truncated=False,available=True):
 counts=collections.Counter(); unknown=0; lines=raw.splitlines(); matched=0
 for line in lines[:LINE_CAP]:
  # docker --timestamps prefix. Unrecognized format is UNKNOWN, not absence.
  prefix,sep,payload=line.partition(b' ')
  if not sep or not re.fullmatch(rb'\d{4}-\d\d-\d\dT[0-9:.]+Z',prefix):unknown+=1;continue
  try:
   text=payload.decode('utf-8')
   if source=='app':
    marker='[PersonalMCPPerf] '
    if marker not in text:continue
    obj=json.loads(text.split(marker,1)[1])
    request=obj.get('request')
    if not isinstance(request,str) or not 1<=len(request)<=128:continue
    alias=TRACES.get(hashlib.sha256(request.encode('utf-8')).hexdigest())
    if alias is None:continue
    matched+=1;failure=obj.get('failure')
    if failure is None:counts[alias+'|NO_FAILURE_RECORDED']+=1;continue
    if not isinstance(failure,dict):unknown+=1;continue
    stage=failure.get('stage');cause=failure.get('cause')
    counts[alias+'|'+(stage if stage in STAGES else 'UNKNOWN_STAGE')+'|'+(cause if cause in CAUSES else 'UNKNOWN_CAUSE')+'|'+sqlstate(failure.get('sql_state'))]+=1
   else:
    obj=json.loads(text)
    if not isinstance(obj,dict) or 'sql_state_code' not in obj:unknown+=1;continue
    state=sqlstate(obj['sql_state_code'])
    counts['UNATTRIBUTED_WINDOW|'+state+'|'+category(state,obj.get('message'))]+=1;matched+=1
  except (ValueError,TypeError,UnicodeError,AttributeError):unknown+=1
 capped=truncated or len(lines)>LINE_CAP
 return {'source':source,'bytes':len(raw),'lines_seen':min(len(lines),LINE_CAP),'truncated':capped,'available':available,'parse_unknown':unknown,'coverage':'UNKNOWN','counts_are_lower_bounds':True,'matched':matched,'raw_prefix_sha256':hashlib.sha256(raw).hexdigest(),'counts':dict(sorted(counts.items()))}

def collect(cid):
 # argv only; a validated immutable full CID, no shell, no config mutation.
 if not re.fullmatch('[a-f0-9]{64}',cid):raise ValueError('immutable container ID required')
 proc=subprocess.Popen(['docker','logs','--timestamps','--since',SINCE,'--until',UNTIL,cid],stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=subprocess.STDOUT)
 timed_out=threading.Event()
 def expire():timed_out.set();proc.kill()
 timer=threading.Timer(15,expire);timer.start();data=bytearray();capped=False;line_count=0
 try:
  while True:
   chunk=proc.stdout.read(min(4096,BYTE_CAP+1-len(data)))
   if not chunk:break
   data.extend(chunk);line_count+=chunk.count(b'\n')
   if len(data)>BYTE_CAP or line_count>=LINE_CAP:
    capped=True;proc.kill();break
  proc.wait(timeout=5)
 finally:
  timer.cancel();proc.stdout.close()
  if proc.poll() is None:proc.kill();proc.wait(timeout=5)
 return bytes(data[:BYTE_CAP]),capped or timed_out.is_set(),proc.returncode==0

def main():
 parser=argparse.ArgumentParser();parser.add_argument('--execute-existing-log-read',action='store_true');parser.add_argument('--app-cid');parser.add_argument('--postgres-cid');args=parser.parse_args()
 if not args.execute_existing_log_read:raise SystemExit('REVIEW_ONLY: execution requires explicit authorization flag and verified immutable CIDs')
 if not args.app_cid or not args.postgres_cid:raise SystemExit('two root-verified immutable CIDs required')
 # Validate both before any read. No retry; exactly one read/source.
 if not all(re.fullmatch('[a-f0-9]{64}',x) for x in (args.app_cid,args.postgres_cid)):raise SystemExit('invalid immutable CID')
 results=[]
 for source,cid in [('app',args.app_cid),('postgres',args.postgres_cid)]:
  try:raw,truncated,available=collect(cid);results.append(reduce_bytes(source,raw,truncated,available))
  except (OSError,subprocess.SubprocessError):results.append({'source':source,'coverage':'UNKNOWN','available':False,'classification':'LOG_UNAVAILABLE'})
 output=json.dumps({'status':'EXISTING_LOGS_ONLY_NOT_CAUSAL_PROOF','window':{'since':SINCE,'until':UNTIL},'sources':results},sort_keys=True)
 if len(output.encode())>16384:raise SystemExit('fixed export cap exceeded; no raw output')
 print(output)
if __name__=='__main__':main()
