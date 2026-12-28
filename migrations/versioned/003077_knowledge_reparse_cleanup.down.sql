-- Deliberately retain receipts on application rollback. Removing evidence can
-- enable repeating an uncertain cleanup. A later reviewed retention migration
-- may remove this additive table after every recorded operation is reconciled.
SELECT 1;
