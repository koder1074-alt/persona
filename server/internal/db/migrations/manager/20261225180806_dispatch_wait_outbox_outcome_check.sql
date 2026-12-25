-- The outbox row is inserted only after the dispatch wait state machine wins the open->hit CAS.
-- Its only value is dispatchwaitwire.OutcomeHit (server/internal/assistant/dispatch/dispatchwaitwire).
-- N-1 writers use the same value, so NOT VALID protects future writes without scanning existing rows.
ALTER TABLE dispatch_wait_wake_outbox
    ADD CONSTRAINT dispatch_wait_wake_outbox_outcome_check
        CHECK (outcome IN ('hit')) NOT VALID;
