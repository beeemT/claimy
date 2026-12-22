-- +goose Up
-- MySQL commits DDL before Goose records the version. Allow a retry after interruption.
CREATE TABLE IF NOT EXISTS queue_schedule (
    group_id BIGINT UNSIGNED NOT NULL PRIMARY KEY,
    wake_at DATETIME(6) NULL,
    KEY idx_queue_wake_at (wake_at),
    CONSTRAINT fk_schedule_group FOREIGN KEY (group_id) REFERENCES app_groups (id)
) ENGINE=InnoDB;

ALTER TABLE request_results
    MODIFY outcome ENUM('acquired', 'busy', 'released', 'expiry_changed', 'queued') NOT NULL;

CREATE TABLE IF NOT EXISTS claim_queue (
    seq BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    ticket_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    group_id BIGINT UNSIGNED NOT NULL,
    app_id BIGINT UNSIGNED NULL,
    environments SET('sandbox', 'prod') NOT NULL,
    actor_json JSON NOT NULL,
    principal_kind ENUM('gitlab_job', 'rest_user', 'google_chat_user') NOT NULL,
    principal_issuer VARCHAR(255) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    principal_id VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    request_id VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    wait_until DATETIME(6) NOT NULL,
    requested_expires_at DATETIME(6) NULL,
    status ENUM('queued', 'granted', 'acquired', 'cancelled', 'expired') NOT NULL,
    claim_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NULL,
    PRIMARY KEY (seq),
    UNIQUE KEY uq_queue_ticket (ticket_id),
    UNIQUE KEY uq_queue_claim (claim_id),
    UNIQUE KEY uq_queue_request (principal_kind, principal_issuer, principal_id, request_id),
    KEY idx_queue_order (group_id, status, seq),
    CONSTRAINT fk_queue_group FOREIGN KEY (group_id) REFERENCES app_groups (id),
    CONSTRAINT fk_queue_app FOREIGN KEY (group_id, app_id) REFERENCES apps (group_id, id),
    CONSTRAINT fk_queue_request FOREIGN KEY (principal_kind, principal_issuer, principal_id, request_id)
        REFERENCES request_results (principal_kind, principal_issuer, principal_id, request_id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- +goose Down
DROP TABLE claim_queue;
DELETE FROM request_results WHERE outcome = 'queued';
ALTER TABLE request_results
    MODIFY outcome ENUM('acquired', 'busy', 'released', 'expiry_changed') NOT NULL;
DROP TABLE queue_schedule;
