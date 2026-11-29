"""Generate the fixed enum helper from the reviewed overlay specification."""
import pathlib,sys
from prepare_overlay import SPECS,constant
root=pathlib.Path(sys.argv[1]).resolve()
labels=[label for group in SPECS.values() for label,*_ in group]
assert len(set(labels))==len(labels) and len(labels)<64
source='//go:build portal_gate_replay\n\npackage service\n\nimport ("context";"sync/atomic";"github.com/Tencent/WeKnora/internal/types")\n\n'
source+='type portalGateCode uint8\nconst (portalGateUnknown portalGateCode=iota\n'
source+='\n'.join(constant(label) for label in labels)+'\nportalGateCount)\n'
source+='var portalGateNames = [portalGateCount]string{"unknown",'+','.join('"'+s+'"' for s in labels)+'}\n'
source+=(pathlib.Path(__file__).parent/'observer_tail.go.txt').read_text()
target=root/'internal/application/service/portal_gate_replay_observer.go'
assert not target.exists();target.write_text(source,encoding='utf8')
print('generated fixed observer helper; no build or execution')
