from pathlib import Path
import json, hashlib, subprocess
ROOT=Path(__file__).resolve().parents[2]
OUT=Path(__file__).resolve().parent/'generated'
# Every edit is additive, immediately within an existing branch. Exact anchors fail closed.
PATCHES={
'internal/application/service/portal_mcp.go':[
('execution, e := t.SearchContext(ctx)\n\tif e != nil {','execution, e := t.SearchContext(ctx)\n\tif e != nil {\n\t\tgrepObserve(ctx, grepSearchContext, e)'),
('if e = t.Revalidate(ctx); e != nil {','if e = t.Revalidate(ctx); e != nil {\n\t\t\tgrepObserve(ctx, grepTargetRevalidate, e)'),
('params, e = access.GuardPortalRetrieval(execution, engine.EngineType(), params)\n\t\tif e != nil {','params, e = access.GuardPortalRetrieval(execution, engine.EngineType(), params)\n\t\tif e != nil {\n\t\t\tgrepObserve(ctx, grepRetrievalGuard, e)'),
('if e != nil {\n\t\t\tif portalBatchAuthorizationError(e) {','if e != nil {\n\t\t\tgrepObserve(ctx, grepRetrievalError, e)\n\t\t\tif portalBatchAuthorizationError(e) {'),
('candidate.SourceType != types.ChunkSourceType {','candidate.SourceType != types.ChunkSourceType {\n\t\t\t\t\tgrepObserve(ctx, grepCandidateGate, access.ErrForbidden)'),
('row, e := s.document(ctx, t, candidate.KnowledgeID)\n\t\t\t\tif e != nil {','row, e := s.document(ctx, t, candidate.KnowledgeID)\n\t\t\t\tif e != nil {\n\t\t\t\t\tgrepObserve(ctx, grepDocument, e)'),
('read, e := s.publishedDocumentContext(ctx, candidate.KnowledgeID)\n\t\t\t\tif e != nil {','read, e := s.publishedDocumentContext(ctx, candidate.KnowledgeID)\n\t\t\t\tif e != nil {\n\t\t\t\t\tgrepObserve(ctx, grepPublishedContext, e)'),
('chunk, e := s.Chunks.GetChunkByID(read, descriptor.TenantID, candidate.ChunkID)\n\t\t\t\tif e != nil {','chunk, e := s.Chunks.GetChunkByID(read, descriptor.TenantID, candidate.ChunkID)\n\t\t\t\tif e != nil {\n\t\t\t\t\tgrepObserve(ctx, grepChunkRead, e)'),
('chunk.Content != candidate.Content {','chunk.Content != candidate.Content {\n\t\t\t\t\tgrepObserve(ctx, grepCanonicalGate, access.ErrForbidden)'),
('text, e := access.SanitizePortalText(chunk.Content)\n\t\t\t\tif e != nil {','text, e := access.SanitizePortalText(chunk.Content)\n\t\t\t\tif e != nil {\n\t\t\t\t\tgrepObserve(ctx, grepSanitize, e)'),
],
'internal/application/service/portal_search_batch.go':[
('group, err := access.PortalGroupSearchContext(ctx, b.targets)\n\tif err != nil {','group, err := access.PortalGroupSearchContext(ctx, b.targets)\n\tif err != nil {\n\t\tgrepObserve(ctx, grepGroupContext, err)'),
('if err != nil {\n\t\tif b.shared != nil &&','if err != nil {\n\t\tgrepObserve(ctx, grepBatchBackend, err)\n\t\tif b.shared != nil &&'),
('execution, e := target.SearchContext(ctx)\n\t\t\tif e == nil {','execution, e := target.SearchContext(ctx)\n\t\t\tif e != nil {\n\t\t\t\tgrepObserve(ctx, grepSplitContext, e)\n\t\t\t}\n\t\t\tif e == nil {'),
('call.results[id], e = b.engine.Retrieve(execution, narrow)','call.results[id], e = b.engine.Retrieve(execution, narrow)\n\t\t\t\tif e != nil {\n\t\t\t\t\tgrepObserve(ctx, grepSplitBackend, e)\n\t\t\t\t}'),
('!portalContains(byKB[candidate.KnowledgeBaseID], candidate.KnowledgeID) {','!portalContains(byKB[candidate.KnowledgeBaseID], candidate.KnowledgeID) {\n\t\t\t\tgrepObserve(ctx, grepBatchCandidateGate, access.ErrForbidden)'),
]}
EXPECTED = {"internal/application/service/portal_mcp.go":"89f45588de785947ec49d755c4751f96d2b5e3420ee463677eae5d132dc350b7", "internal/application/service/portal_search_batch.go":"874990283cfaf558e97565b6fce3d9368b083eda7610e7b4145345fefd3ff4c7"}
def generate():
 OUT.mkdir(exist_ok=True); mapping={}; manifest={}
 for rel,patches in PATCHES.items():
  source=(ROOT/rel).read_text(encoding='utf-8'); edited=source
  canonical=subprocess.check_output(['git','show','de5c031724e0b8679d28dd0af5993a30e8b2e900:'+rel],cwd=ROOT).decode('utf-8')
  if source != canonical: raise ValueError('working source differs from canonical Git LF: '+rel)
  if hashlib.sha256(source.encode()).hexdigest() != EXPECTED[rel]: raise ValueError('exact de5 source mismatch: '+rel)
  for index,(old,new) in enumerate(patches):
   expected = 2 if rel.endswith("portal_mcp.go") and index == 1 else 1
   if edited.count(old) != expected: raise ValueError("fixed anchor count mismatch: "+rel)
   edited=edited.replace(old,new)
  restored=edited
  for old,new in reversed(patches): restored=restored.replace(new,old)
  assert restored==source
  target=OUT/Path(rel).name;target.write_bytes(edited.encode('utf-8'))
  mapping[str(ROOT/rel)]=str(target)
  manifest[rel]={'source_sha256':hashlib.sha256((ROOT/rel).read_bytes()).hexdigest(),'canonical_git_lf_sha256':hashlib.sha256(canonical.encode()).hexdigest(),'overlay_sha256':hashlib.sha256(target.read_bytes()).hexdigest(),'inverse_equal':True}
 (OUT/'overlay.json').write_text(json.dumps({'Replace':mapping},indent=2))
 (OUT/'manifest.json').write_text(json.dumps(manifest,indent=2))
if __name__=='__main__':generate()
