-- Non-Compliant Form (Throws 400 when transaction already rolled back)
BEGIN
  BEGIN TRANSACTION;

  UPDATE `fin_ledger_04_anl.account_dim`
     SET balance_amt = balance_amt - 100
   WHERE account_id = 'A';

  UPDATE `fin_ledger_04_anl.account_dim`
     SET balance_amt = balance_amt + 100
   WHERE account_id = 'B';

  COMMIT TRANSACTION;
EXCEPTION WHEN ERROR THEN
  ROLLBACK TRANSACTION;

  RAISE;
END;
