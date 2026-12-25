package postgres

import (
	"context"
	"time"
)

func (q *Queries) DeliveryReady(ctx context.Context, operation string, id int64, now time.Time) (bool, error) {
	var ready bool
	err := q.db.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM worker_delivery_retries WHERE operation=$1 AND entity_id=$2 AND (exhausted OR next_attempt_at>$3))`, operation, id, now).Scan(&ready)
	return ready, err
}

func (q *Queries) RecordDeliveryFailure(ctx context.Context, operation string, id int64, cause string, suspend bool, retryAfter time.Duration) error {
	_, err := q.db.Exec(ctx, `INSERT INTO worker_delivery_retries(operation,entity_id,attempts,next_attempt_at,last_error,updated_at,exhausted)
 SELECT $1,$2,1,failed_at+GREATEST(interval '1 minute',$5::double precision * interval '1 second'),$3,failed_at,$4
 FROM (SELECT COALESCE((SELECT override_now FROM app_clock WHERE singleton), statement_timestamp()) AS failed_at) AS failure
 ON CONFLICT(operation,entity_id) DO UPDATE SET
 attempts=LEAST(worker_delivery_retries.attempts+1,8),
 next_attempt_at=GREATEST(EXCLUDED.next_attempt_at, EXCLUDED.updated_at + interval '1 minute' * power(2,LEAST(worker_delivery_retries.attempts,6))),
 exhausted=EXCLUDED.exhausted OR worker_delivery_retries.attempts+1>=8,
 last_error=EXCLUDED.last_error,updated_at=EXCLUDED.updated_at`, operation, id, cause, suspend, retryAfter.Seconds())
	return err
}

func (q *Queries) ClearDeliveryRetry(ctx context.Context, operation string, id int64) error {
	_, err := q.db.Exec(ctx, `DELETE FROM worker_delivery_retries WHERE operation=$1 AND entity_id=$2`, operation, id)
	return err
}

func (q *Queries) DeliveryRetryIDs(ctx context.Context, operation string, now time.Time) ([]int64, error) {
	rows, err := q.db.Query(ctx, `SELECT entity_id FROM worker_delivery_retries WHERE operation=$1 AND NOT exhausted AND next_attempt_at<=$2 ORDER BY entity_id`, operation, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

const DailyCardOperation = "daily_card"

func (q *Queries) ClaimDailyCardRetry(ctx context.Context, id int64, now time.Time) (bool, error) {
	tag, err := q.db.Exec(ctx, `UPDATE worker_delivery_retries SET exhausted=true,updated_at=$3,last_error='unconfirmed retry'
 WHERE operation=$1 AND entity_id=$2 AND NOT exhausted AND next_attempt_at<=$3`, DailyCardOperation, id, now)
	return tag.RowsAffected() == 1, err
}

// LockDailyCardHold serializes completion with recovery by a button click.
func (q *Queries) LockDailyCardHold(ctx context.Context, id int64) (bool, error) {
	var held bool
	err := q.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM worker_delivery_retries WHERE operation=$1 AND entity_id=$2 AND exhausted FOR UPDATE)`, DailyCardOperation, id).Scan(&held)
	return held, err
}

func (q *Queries) ConfirmDailyCard(ctx context.Context, id, messageID int64) error {
	if err := q.SetDailyTaskCardMessageID(ctx, id, messageID); err != nil {
		return err
	}
	return q.ClearDeliveryRetry(ctx, DailyCardOperation, id)
}
