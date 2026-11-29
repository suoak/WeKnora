"""Prepare a test-only observation overlay of exact main7ec. Never builds/runs it."""
import argparse,hashlib,json,pathlib,re,subprocess
BASE='7ec46cacf22c814eecbfd478c0b6c09fbda045ef'
SOURCE='internal/application/service/portal_mcp.go'
# Every entry corresponds, in source order, to an existing error return.
# Expressions inspect already-owned fields; no I/O or authorization method is
# re-executed. D2 allows only the pure text probe to replay failed projection.
# Membership/digest-only bits are inferred when all
# simpler predicates in the already-failed OR expression are false.
SPECS={
 'document':[
  ('document_admission','portalGateAdmissionMask(s.Knowledge == nil)', '-1','ctx'),
  ('document_published_context','0','-1','ctx'),
  ('document_metadata_read','0','-1','read'),
  ('document_metadata_identity','portalGateKnowledgeMask(row, d.TenantID, d.ID)','-1','read'),
  ('document_title_projection','0','-1','read'),
  ('document_exact_source_proof','0','-1','read')],
 'ReadDocument':[
  ('read_scope','0','-1','ctx'),('read_document_metadata','0','-1','ctx'),
  ('read_chunk_dependency','portalGateBitDependency','-1','ctx'),
  ('read_published_context','0','-1','ctx'),('read_chunks_query','0','-1','read'),
  ('read_full_chunk_cap','0','len(chunks)','read'),
  ('read_chunk_identity','portalGateReadChunkMask(c, row.TenantID, id, row.KnowledgeBaseID)','len(chunks)','read'),
  ('read_chunk_type','portalGateBitNonText','len(chunks)','read'),
  ('read_text_projection','access.PortalTextProbeMask(c.Content)','len(chunks)','read'),
  ('read_final_target','0','len(chunks)','read'),
  ('read_final_publication','0','len(chunks)','read'),('read_no_target','portalGateBitMembership','-1','ctx')],
 'searchPortalTarget':[
  ('target_search_context','0','-1','ctx'),('target_before_mode_revalidate','0','-1','ctx'),
  ('target_retrieval_guard','0','-1','ctx'),('target_retrieval_authorization','0','-1','ctx'),
  ('target_after_retrieval_revalidate','0','-1','ctx'),
  ('target_candidate_identity','portalGateCandidateMask(candidate, descriptor.ID)','-1','ctx'),
  ('target_duplicate_candidate_content','portalGateBitContent','-1','ctx'),
  ('target_document_metadata','0','-1','ctx'),('target_published_context','0','-1','ctx'),
  ('target_chunk_read','0','-1','read'),
  ('target_chunk_canonical','portalGateCanonicalChunkMask(chunk, descriptor.TenantID, row.ID, descriptor.ID, candidate.Content)','-1','read'),
  ('target_text_projection','access.PortalTextProbeMask(chunk.Content)','-1','read'),('target_cross_mode_content','portalGateBitContent','-1','ctx')],
 'search':[
  ('search_arguments','0','-1','ctx'),('search_mode','0','-1','ctx'),('search_query_policy','0','-1','ctx'),
  ('search_pattern_compile','0','-1','ctx'),('search_scope','0','-1','ctx'),
  ('search_target_propagated_error','0','-1','ctx'),('search_group_error','0','-1','ctx'),
  ('search_context_error','0','-1','ctx'),('search_rank_merge','0','-1','ctx'),
  ('search_final_target_missing','portalGateBitMembership','-1','ctx'),
  ('search_final_document_metadata','0','-1','ctx'),('search_final_published_context','0','-1','ctx'),
  ('search_final_chunk_read','0','-1','read'),
  ('search_final_canonical','portalGateFinalChunkMask(chunk, ranked.TenantID, row.ID, ranked.KBID)','-1','read'),
  ('search_final_text_projection','0','-1','read'),
  ('search_consumer_publication','0','-1','ctx'),('search_consumer_target','0','-1','ctx'),
  ('search_consumer_dependency','portalGateBitDependency','-1','ctx'),('search_consumer_error','0','-1','ctx'),
  ('search_final_authorization','0','-1','ctx'),('search_final_publication','0','-1','ctx')]
}
def constant(label):return 'portalGate'+''.join(p.title() for p in label.split('_'))
def eligible(line):
 s=line.strip()
 return s.startswith('return nil,') or s=='return targetErr' or (
  s.startswith('return outcome,') and not re.search(r',\s*nil\s*$',s))
def prepare(worktree,outdir):
 worktree=pathlib.Path(worktree).resolve();outdir=pathlib.Path(outdir).resolve()
 original=subprocess.check_output(['git','show',BASE+':'+SOURCE],cwd=worktree)
 blob=subprocess.check_output(['git','rev-parse',BASE+':'+SOURCE],cwd=worktree,text=True).strip()
 tracked=(worktree/SOURCE).read_bytes().replace(b'\r\n',b'\n')
 if tracked!=original:raise ValueError('tracked main source differs from exact reviewed baseline')
 source=original.decode();functions=list(re.finditer(r'^func .*$',source,re.M))
 replacements=[];manifest=[]
 for name,spec in SPECS.items():
  start=next(m for m in functions if re.search(r'\b'+name+r'\(',m.group()))
  end=next((m.start() for m in functions if m.start()>start.start()),len(source))
  body=source[start.start():end];lines=body.splitlines(keepends=True)
  returns=[i for i,line in enumerate(lines) if eligible(line)]
  if len(returns)!=len(spec):raise ValueError('fixed error-return layout mismatch: '+name)
  for index,(label,mask,length,readctx) in zip(returns,spec):
   indent=re.match(r'\s*',lines[index]).group()
   insertion=indent+'// PORTAL_GATE_REPLAY_OBSERVE '+label+'\n'+indent+(
    'portalGateObserve(ctx, '+constant(label)+', '+mask+', '+length+', '+readctx+')\n')
   manifest.append({'gate':label,'function':name,'relative_line':index+1,
    'source_line':source[:start.start()].count('\n')+index+1,
    'return_sha256':hashlib.sha256(lines[index].encode()).hexdigest(),
    'inserted_sha256':hashlib.sha256(insertion.encode()).hexdigest()})
   lines[index]=insertion+lines[index]
  replacements.append((start.start(),end,''.join(lines)))
 observed=source
 for start,end,body in sorted(replacements,reverse=True):observed=observed[:start]+body+observed[end:]
 marker='\n// Present only in the reviewed test overlay, never in production source.\n'+(
  'func portalGateReplayOverlayBase() string { return "'+BASE+'" }\n')
 observed+=marker
 # Removing only our two observation lines and marker MUST recover exact bytes.
 stripped=re.sub(r'^([ \t]*)// PORTAL_GATE_REPLAY_OBSERVE [a-z_]+\n\1portalGateObserve\([^\n]*\)\n','',observed,flags=re.M)
 if not stripped.endswith(marker):raise ValueError('overlay marker verification failed')
 stripped=stripped[:-len(marker)]
 if stripped!=source:raise ValueError('overlay changed original if/return/error bytes')
 outdir.mkdir(parents=True,exist_ok=True)
 target=outdir/'portal_mcp.observed.go';target.write_bytes(observed.encode())
 overlay={'Replace':{str(worktree/SOURCE):str(target)}}
 (outdir/'overlay.json').write_text(json.dumps(overlay,indent=2),encoding='utf8')
 result={'base_sha':BASE,'original_blob_sha1':blob,'original_sha256':hashlib.sha256(original).hexdigest(),
  'observed_sha256':hashlib.sha256(observed.encode()).hexdigest(),'error_return_observations':len(manifest),
  'original_conditions_returns_errors_unchanged':True,'observations':manifest,
  'build_or_execution_performed':False,'new_io_authorization_calls':False,
  'pure_projection_replays':['read_text_projection','target_text_projection'],
  'observer_cpu_is_not_latency_comparison':True}
 (outdir/'manifest.json').write_text(json.dumps(result,indent=2),encoding='utf8')
 return result
if __name__=='__main__':
 parser=argparse.ArgumentParser(description=__doc__)
 parser.add_argument('--worktree',required=True);parser.add_argument('--outdir',required=True)
 args=parser.parse_args();result=prepare(args.worktree,args.outdir)
 print(json.dumps({k:v for k,v in result.items() if k!='observations'}))
