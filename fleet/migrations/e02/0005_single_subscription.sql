LOCK TABLE fleet_core.subscription IN ACCESS EXCLUSIVE MODE;

DO $guard$
BEGIN
    IF EXISTS (
        SELECT 1 FROM fleet_core.subscription GROUP BY account_id HAVING count(*) > 1
    ) THEN
        RAISE EXCEPTION 'multiple subscriptions for one account';
    END IF;
END
$guard$;

ALTER TABLE fleet_core.subscription
    ADD CONSTRAINT subscription_account_id_key UNIQUE (account_id) NOT DEFERRABLE INITIALLY IMMEDIATE;
