import copy
import json
import unittest

import check_go_json as check


class EvidenceTests(unittest.TestCase):
    def setUp(self):
        self.required = {"github.com/Tencent/WeKnora/internal/router": ["TestRequired"]}
        self.package = next(iter(self.required))
        self.rows = [{"Action": "start", "Package": self.package},
                     {"Action": "run", "Package": self.package, "Test": "TestRequired"},
                     {"Action": "pass", "Package": self.package, "Test": "TestRequired"},
                     {"Action": "pass", "Package": self.package}]

    def text(self, rows):
        return "\n".join(json.dumps(row) for row in rows)

    def test_real_execution_is_required(self):
        self.assertEqual(check.verify(self.required, self.text(self.rows), 0)["required_passed"], 1)
        for action in ("skip", "fail", "build-fail"):
            with self.subTest(action=action), self.assertRaises(ValueError):
                check.verify(self.required, self.text(self.rows + [{"Action": action}]), 0)

    def test_nonzero_empty_missing_wrong_package_and_truncation_fail(self):
        cases = [(self.text(self.rows), 2), ("", 0), ("not JSON", 0), ("[]", 0),
                 (self.text(self.rows[:2]), 0), (self.text(self.rows[1:]), 0),
                 (self.text(self.rows[2:]), 0),
                 (self.text(self.rows + [{"Action": "run", "Package": self.package, "Test": "TestRequired/child"}]), 0)]
        wrong = copy.deepcopy(self.rows)
        for row in wrong:
            row["Package"] = "github.com/Tencent/WeKnora/internal/handler"
        cases.append((self.text(wrong), 0))
        for text, code in cases:
            with self.subTest(text=text, code=code), self.assertRaises(ValueError):
                check.verify(self.required, text, code)

    def test_manifest_patterns_select_every_required_name_exactly(self):
        import re
        for group, count in [("admin-http-pg", 6), ("admin-http-unit", 21)]:
            required = check.requirements(group)
            tests = [n for names in required.values() for n in names]
            self.assertEqual(len(tests), count)
            selector = re.compile(check.pattern(required))
            for name in tests:
                self.assertTrue(selector.fullmatch(name))
                self.assertFalse(selector.fullmatch(name + "Unrelated"))
            self.assertFalse(selector.fullmatch("TestNothing"))

    def test_source_commit_and_merge_tree_binding(self):
        head, base, merge, tree = [c * 40 for c in "abcd"]
        self.assertEqual(check.bind_source(merge, tree, [base, head], merge, head, base,
                                           "pull_request")["checkout_tree"], tree)
        check.bind_source(head, tree, [base], head, head, "", "workflow_dispatch")
        bad = [(merge, tree, [head, base], merge, head, base, "pull_request"),
               (merge, tree, [base, head], head, head, base, "pull_request"),
               (merge, tree, [base, head], merge, head, "", "workflow_dispatch"),
               (head, tree, [base], head, head, base, "workflow_dispatch"),
               (head, "bad", [base], head, head, "", "workflow_dispatch")]
        for args in bad:
            with self.subTest(args=args), self.assertRaises(ValueError):
                check.bind_source(*args)


if __name__ == "__main__":
    unittest.main()
