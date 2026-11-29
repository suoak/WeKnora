"""Check actual go-list package selection, not only presence of build tags."""
import json
import sys

with open(sys.argv[1], encoding="utf-8") as source:
    text = source.read()
decoder = json.JSONDecoder()
packages = {}
while text.strip():
    obj, end = decoder.raw_decode(text.lstrip())
    packages[obj["ImportPath"].split("/")[-1]] = obj
    text = text.lstrip()[end:]

router = packages["router"]
service = packages["service"]
assert "portal_lexical_scalar_operator_test.go" in router["IgnoredGoFiles"]
assert "portal_lexical_scalar_summary_test.go" in router["IgnoredGoFiles"]
assert "portal_lexical_scalar_default_test.go" in router["TestGoFiles"]
assert "portal_lexical_scalar_readonly_binding.go" in service["IgnoredGoFiles"]
print(json.dumps({"default_harness_excluded": True, "default_binding_excluded": True}))
