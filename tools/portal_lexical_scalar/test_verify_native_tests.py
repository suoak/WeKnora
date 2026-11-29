import unittest

from verify_native_tests import NATIVE, verify


class NativeGateTest(unittest.TestCase):
    def test_every_native_must_pass(self):
        events = [{"Test": name, "Action": "pass"} for name in NATIVE]
        self.assertEqual(verify(events)["native_pg_passed"], 3)
        for bad in ("skip", "fail"):
            altered = [dict(event) for event in events]
            altered[0]["Action"] = bad
            with self.assertRaises(ValueError):
                verify(altered)
        with self.assertRaises(ValueError):
            verify(events[1:])


if __name__ == "__main__":
    unittest.main()
