"""Live operator must not read stdin/dependencies in credential-free CI."""
from pathlib import Path
import sys
raw = Path(sys.argv[1]).read_text()
assert "--- SKIP: TestControlledListKBFinalAuthOperator" in raw
assert "requires deliberate operator execution and protected stdin" in raw
assert "CONTROLLED_LISTKB_FINAL_AUTH_OPERATOR_ROW:" not in raw
assert "--- FAIL" not in raw
