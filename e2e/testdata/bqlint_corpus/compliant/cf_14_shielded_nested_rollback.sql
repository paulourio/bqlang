-- Corrected Form (Absorbs redundant rollback signals gracefully)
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
  BEGIN
    ROLLBACK TRANSACTION;
  EXCEPTION WHEN ERROR THEN
    -- Transaction was already cancelled by engine
  END;

  RAISE;
END;
