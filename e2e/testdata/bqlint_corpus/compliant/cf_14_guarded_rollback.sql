-- Corrected Form (rolls back only while the transaction is open, then re-raises the original error)
DECLARE in_tx BOOL DEFAULT FALSE;

BEGIN
  BEGIN TRANSACTION;

  SET in_tx = TRUE;

  UPDATE `fin_ledger_04_anl.account_dim`
     SET balance_amt = balance_amt - 100
   WHERE account_id = 'A';

  UPDATE `fin_ledger_04_anl.account_dim`
     SET balance_amt = balance_amt + 100
   WHERE account_id = 'B';

  COMMIT TRANSACTION;

  SET in_tx = FALSE;
EXCEPTION WHEN ERROR THEN
  IF in_tx THEN
    ROLLBACK TRANSACTION;
  END IF;

  RAISE;
END;
