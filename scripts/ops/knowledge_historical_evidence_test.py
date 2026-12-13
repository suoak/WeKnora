"""Native scoped-evidence tests, isolated synthetic PostgreSQL only."""
import os
from pathlib import Path
import unittest

import knowledge_historical_evidence as recovery
import knowledge_historical_attribution_test as fixtures


@unittest.skipUnless(os.environ.get("HISTORICAL_ATTRIBUTION_TEST_DATABASE")=="synthetic_history_test",
                     "dedicated synthetic PostgreSQL database required")
class HistoricalEvidenceTest(unittest.TestCase):
    def setUp(self):
        self.fixture=fixtures.NativeOperatorTest("test_plan_checksum_and_target_are_bound")
        self.fixture.setUp();self.db=self.fixture.db
        migration=Path(__file__).resolve().parents[2]/"migrations/versioned/003067_knowledge_historical_person_evidence.up.sql"
        self.db.query(migration.read_text()+" SELECT to_json(true);")
        self.db.query("UPDATE users SET tenant_id=2 WHERE id='creator'; "
                      "UPDATE knowledge_bases SET creator_id='creator' WHERE id='kb'; "
                      "UPDATE audit_logs SET created_at='2020-01-01T00:00:00Z'; SELECT to_json(true);")

    def tearDown(self):
        self.fixture.tearDown()

    def plan(self, test_accounts=()):
        return recovery.make_plan(self.db,["audit"],test_accounts)

    def test_scoped_creator_snapshot_apply_resume_revert_without_membership_or_original_changes(self):
        before=self.fixture.snapshot();plan=self.plan()
        self.assertEqual(len(plan["rows"]),1)
        recovery.validate(self.db,plan,plan["sha256"])
        result=self.db.query(recovery.apply_sql(plan));self.assertEqual(len(result["inserted"]),1)
        self.assertEqual(self.db.query(recovery.apply_sql(plan))["inserted"],[])
        receipt=recovery.recover_receipt(self.db,plan,{"inserted":[]})
        self.assertEqual(receipt["inserted"],result["inserted"])
        self.assertEqual(self.fixture.snapshot(),before)
        self.assertEqual(self.db.readonly("SELECT to_json(count(*)) FROM tenant_members"),0)
        self.assertEqual(self.db.query(recovery.revert_sql(plan,receipt["inserted"]))["removed"],1)
        self.assertEqual(self.fixture.snapshot(),before)
        self.assertEqual(self.db.readonly("SELECT to_json(count(*)) FROM knowledge_historical_person_evidence"),0)
        with self.assertRaisesRegex(ValueError,"missing"):
            recovery.recover_receipt(self.db,plan,receipt)

    def test_changed_evidence_refuses_resume_and_is_not_cascaded_by_revert(self):
        plan=self.plan();result=self.db.query(recovery.apply_sql(plan))
        self.db.query("UPDATE knowledge_historical_person_evidence SET name_snapshot='changed'; SELECT to_json(true);")
        self.assertEqual(self.db.query(recovery.revert_sql(plan,result["inserted"]))["removed"],0)
        with self.assertRaisesRegex(ValueError,"differs"):
            recovery.recover_receipt(self.db,plan,result)

    def test_unrelated_tenant_conflicting_actors_and_api_compatibility_are_not_recovery_evidence(self):
        mutations=[
            "UPDATE audit_logs SET tenant_id=2",
            "UPDATE audit_logs SET details='{\"api_key_id\":\"5\"}'",
            "INSERT INTO audit_logs(tenant_id,actor_user_id,action,scope_type,scope_id,target_type,target_id,outcome,details,created_at) "
            "VALUES(1,'registered','kb.created','knowledge_base','kb','knowledge_base','kb','success','{}','2020-01-01')",
        ]
        self.db.query(mutations[0]+"; SELECT to_json(true);")
        self.assertEqual(self.plan()["rows"],[])
        self.db.query("UPDATE audit_logs SET tenant_id=1; "+mutations[1]+"; SELECT to_json(true);")
        self.assertEqual(self.plan()["rows"],[])
        self.db.query("UPDATE audit_logs SET details='{}'; "+mutations[2]+"; SELECT to_json(true);")
        self.assertEqual(self.plan()["rows"],[])

    def test_plan_revalidation_skips_changed_document_user_or_kb(self):
        for table,change,reset in [
            ("knowledges","body='changed' WHERE id='audit'","body='body A' WHERE id='audit'"),
            ("users","username='renamed' WHERE id='creator'","username='Audited creator' WHERE id='creator'"),
            ("knowledge_bases","creator_id='registered' WHERE id='kb'","creator_id='creator' WHERE id='kb'"),
        ]:
            plan=self.plan()
            self.db.query("UPDATE "+table+" SET "+change+"; SELECT to_json(true);")
            self.assertEqual(self.db.query(recovery.apply_sql(plan))["inserted"],[])
            self.db.query("UPDATE "+table+" SET "+reset+"; SELECT to_json(true);")

    def test_explicit_test_account_annotation_and_deletion_are_respected(self):
        plan=self.plan(["creator"]);self.assertEqual(plan["rows"][0]["identity_kind"],"test_account")
        result=self.db.query(recovery.apply_sql(plan));self.assertEqual(len(result["inserted"]),1)
        self.assertEqual(self.db.readonly("SELECT to_json(identity_kind) FROM knowledge_historical_person_evidence"),"test_account")
        self.db.query(recovery.revert_sql(plan,result["inserted"]))
        self.db.query("UPDATE users SET deleted_at=now() WHERE id='creator'; SELECT to_json(true);")
        self.assertEqual(self.plan()["rows"],[])
        with self.assertRaisesRegex(ValueError,"annotation"):
            recovery.make_plan(self.db,["audit"],["unrelated-person"])

    def test_old_supplement_hashes_survive_evidence_migration(self):
        # The evidence uses another table, so the old 3066 revert receipt remains exact.
        self.db.query("UPDATE users SET tenant_id=1 WHERE id='creator'; SELECT to_json(true);")
        old=self.fixture.make_plan()
        self.assertTrue(old["rows"])
        import knowledge_historical_attribution as shared
        result=self.db.query(shared.apply_batch_sql(old,old["rows"]))
        self.assertEqual(self.db.query(shared.revert_sql(old,result["inserted"]))["removed"],len(result["inserted"]))


if __name__=="__main__":
    unittest.main(verbosity=2)
