"""Generate exact-main7ec operator-only overlays; no build or execution."""
import argparse
import hashlib
import json
from pathlib import Path
import subprocess

BASE='7ec46cacf22c814eecbfd478c0b6c09fbda045ef'
PERSONAL='internal/mcpserver/personal.go'
PROJECTION='internal/application/repository/retriever/postgres/portal_scope.go'
CANDIDATES=100
BATCH_BYTES=8<<20
CHUNK_BYTES=BATCH_BYTES//CANDIDATES


def prepare(worktree,outdir):
    root=Path(worktree).resolve()
    output=Path(outdir).resolve()
    output.mkdir(parents=True,exist_ok=True)
    replacements={}
    observations=[]
    for relative in [PERSONAL,PROJECTION]:
        raw=subprocess.check_output(['git','show',BASE+':'+relative],cwd=root)
        if (root/relative).read_bytes().replace(b'\r\n',b'\n')!=raw:
            raise ValueError('working source differs from pinned base')
        source=raw.decode('utf8')
        if relative==PERSONAL:
            anchor='\t\trows, e := s.knowledge.ReadDocument(ctx, r.GetString("knowledge_id", ""))\n'
            insertion=('\t\t// DOCUMENT_INDEX_PROBE_OPERATOR_BRANCH\n'
                '\t\tif portalDocumentIndexProbeRequested(ctx) {\n'
                '\t\t\treturn s.personalDocumentIndexProbe(ctx, r)\n\t\t}\n')
            marker='\nfunc portalDocumentIndexProbeOverlayBase() string { return "'+BASE+'" }\n'
            if source.count(anchor)!=1:
                raise ValueError('MCP nonempty-query branch layout changed')
            observed=source.replace(anchor,insertion+anchor)+marker
            recovered=observed[:-len(marker)].replace(insertion,'')
            changes='operator-context branch only; original code remains as unmarked fallback'
        else:
            anchor='return `(SELECT acl_projection.content FROM chunks acl_projection\n'
            bounded=('return `(SELECT CASE WHEN octet_length(acl_projection.content)<='+str(CHUNK_BYTES)+
                ' THEN acl_projection.content ELSE NULL END FROM chunks acl_projection\n')
            if source.count(anchor)!=1:
                raise ValueError('canonical text projection layout changed')
            marker='\nfunc DocumentIndexProbeProjectionLimit() int { return '+str(CHUNK_BYTES)+' }\n'
            observed=source.replace(anchor,bounded)+marker
            recovered=observed[:-len(marker)].replace(bounded,anchor)
            changes='projection payload ceiling only; WHERE, canonical authority, ranking and LIMIT unchanged'
        if recovered!=source:
            raise ValueError('unexpected original-source mutation')
        target=output/Path(relative).name
        target.write_bytes(observed.encode('utf8'))
        replacements[str(root/relative)]=str(target)
        observations.append(dict(source=relative,original_sha256=hashlib.sha256(raw).hexdigest(),
            observed_sha256=hashlib.sha256(observed.encode()).hexdigest(),reviewed_change=changes,
            reverse_patch_recovers_original_bytes=True))
    manifest=dict(base_sha=BASE,operator_only=True,default_source_unchanged=True,
        candidate_limit=CANDIDATES,candidate_body_projection_per_row_bytes=CHUNK_BYTES,
        candidate_body_projection_batch_ceiling_bytes=CANDIDATES*CHUNK_BYTES,
        application_raw_and_projected_reread_budget_bytes=BATCH_BYTES,
        complete_literal_coverage=False,scope_ranking_topk_predicates_unchanged=True,
        build_or_execution_performed=False,files=observations)
    (output/'overlay.json').write_bytes(json.dumps({'Replace':replacements},indent=2).encode())
    (output/'manifest.json').write_bytes(json.dumps(manifest,indent=2).encode())
    return manifest


if __name__=='__main__':
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--worktree',required=True)
    parser.add_argument('--outdir',required=True)
    args=parser.parse_args()
    result=prepare(args.worktree,args.outdir)
    print(json.dumps({k:v for k,v in result.items() if k!='files'}))
