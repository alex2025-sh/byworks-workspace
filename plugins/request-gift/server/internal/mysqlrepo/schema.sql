-- request-gift storage (MySQL 8.0+ / TiDB).
--
-- Two constraints required by the state machine (see ports.go Repository):
--   1. At most one open request per task: open_task_id is task_id while the
--      request is open and NULL once it is terminal. A UNIQUE index ignores
--      NULLs, so this is "unique(task_id) where state is open".
--      The terminal list must match giftrequest.State.Terminal(); a unit test
--      checks it.
--   2. Optimistic locking: every UPDATE matches on version and bumps it.
--
-- Idempotency keys (one per submit click session) live in their own table; the
-- primary key makes a key belong to exactly one request, so a retried click
-- can never create a second ticket or dispatch.

CREATE TABLE IF NOT EXISTS gift_request (
  id             VARCHAR(64)  NOT NULL,
  task_id        VARCHAR(64)  NOT NULL,
  uid            VARCHAR(64)  NOT NULL,
  rm_id          VARCHAR(64)  NOT NULL,
  state          VARCHAR(32)  NOT NULL,
  round          INT          NOT NULL,
  itsm_ticket_id VARCHAR(64)  NULL,
  version        INT          NOT NULL,
  doc            JSON         NOT NULL,
  created_at     DATETIME(6)  NOT NULL,
  updated_at     DATETIME(6)  NOT NULL,
  open_task_id   VARCHAR(64) GENERATED ALWAYS AS
                   (IF(state IN ('REJECTED', 'SUCCESS', 'FAILED'), NULL, task_id)) STORED,
  PRIMARY KEY (id),
  UNIQUE KEY uk_gift_request_open_task (open_task_id),
  UNIQUE KEY uk_gift_request_itsm_ticket (itsm_ticket_id),
  KEY idx_gift_request_task (task_id),
  KEY idx_gift_request_state_updated (state, updated_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin;

CREATE TABLE IF NOT EXISTS gift_request_idempotency (
  idem_key   VARCHAR(128) NOT NULL,
  request_id VARCHAR(64)  NOT NULL,
  created_at DATETIME(6)  NOT NULL,
  PRIMARY KEY (idem_key),
  KEY idx_gift_request_idempotency_request (request_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin;
