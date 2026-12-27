"""Native sampling semantics on a private TEMP relation; fixture heaps untouched."""
import time
from plan_diagnostics import decode,PlanFailure
def validate(execute,plans,deadline):
 sql=next(x['sql'] for x in plans[0]['queries'] if x['name']=='index_probe')
 if sql.count('FROM chunks ')!=1:raise PlanFailure('TEMP_SEMANTICS_TEMPLATE')
 sample_sql=sql.replace('FROM chunks ','FROM pg_temp.synthetic_chunk_semantics ')
 setup='BEGIN; SET LOCAL statement_timeout=8000; SET LOCAL lock_timeout=2000; CREATE TEMP TABLE synthetic_chunk_semantics(tenant_id INTEGER NOT NULL,knowledge_id VARCHAR(36) NOT NULL,deleted_at TIMESTAMPTZ,is_enabled BOOLEAN NOT NULL,status INTEGER NOT NULL) ON COMMIT DROP;'
 # Only the new TEMP relation is written. No fixture row/distribution is changed.
 one="INSERT INTO pg_temp.synthetic_chunk_semantics VALUES(1,'synthetic-doc-1',NULL,false,2);"
 enabled=lambda n:"INSERT INTO pg_temp.synthetic_chunk_semantics SELECT 1,'synthetic-doc-1',NULL,true,0 FROM generate_series(1,"+str(n)+');'
 script=setup+one+enabled(129)+'\n\\echo SYNTHETIC_BIASED\n'+sample_sql+'TRUNCATE pg_temp.synthetic_chunk_semantics;'+one+enabled(127)+'\n\\echo SYNTHETIC_COMPLETE\n'+sample_sql+"TRUNCATE pg_temp.synthetic_chunk_semantics; INSERT INTO pg_temp.synthetic_chunk_semantics VALUES(2,'synthetic-doc-1',NULL,true,2),(1,'synthetic-doc-1',now(),true,2);\n\\echo SYNTHETIC_EXCLUDED\n"+sample_sql+'ROLLBACK;\n'
 left=deadline-time.monotonic()
 if left<=0:raise PlanFailure('TEMP_SEMANTICS_DEADLINE')
 r=execute(script.encode(),min(20,left))
 if r.returncode!=0 or r.stderr:raise PlanFailure('TEMP_SEMANTICS_CLIENT')
 try:lines=r.stdout.decode('utf-8','strict').splitlines()
 except UnicodeError:raise PlanFailure('TEMP_SEMANTICS_PARSE') from None
 markers=['SYNTHETIC_BIASED','SYNTHETIC_COMPLETE','SYNTHETIC_EXCLUDED'];indexes=[]
 for marker in markers:
  ix=[i for i,s in enumerate(lines) if s==marker]
  if len(ix)!=1:raise PlanFailure('TEMP_SEMANTICS_FRAME')
  indexes.append(ix[0])
 if indexes!=sorted(indexes) or any(s.strip() for s in lines[:indexes[0]]):raise PlanFailure('TEMP_SEMANTICS_FRAME')
 got=[]
 for i,start in enumerate(indexes):
  raw='\n'.join(lines[start+1:indexes[i+1] if i+1<len(indexes) else len(lines)]).encode();v=decode(raw)
  if type(v) is not list or len(v)!=1 or type(v[0]) is not dict:raise PlanFailure('TEMP_SEMANTICS_PARSE')
  if type(v[0].get('sampled_chunk_rows')) is not int or type(v[0].get('probe_incomplete')) is not bool or type(v[0].get('indexed_marker_class')) is not str:raise PlanFailure('TEMP_SEMANTICS_PARSE')
  got.append(v[0])
 expected=[{'sampled_chunk_rows':129,'probe_incomplete':True,'indexed_marker_class':'NOT_PROVEN'},{'sampled_chunk_rows':128,'probe_incomplete':False,'indexed_marker_class':'PRESENT_MARKER'},{'sampled_chunk_rows':0,'probe_incomplete':False,'indexed_marker_class':'NO_CHUNK_ROWS'}]
 if got!=expected:raise PlanFailure('TEMP_SEMANTICS_MISMATCH')
 return {'temp_relation_only':True,'fixture_mutations':0,'biased_incomplete_not_absence':True,'complete_disabled_marker_present':True,'tenant_soft_delete_excluded':True,'semantic_queries':3}
