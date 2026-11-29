// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package honkerbench

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	honker "github.com/russellromney/honker-go"
)

// TestProbeParts times the two statements of a claim on their own, as
// claim_batch in honker-core/src/honker_ops.rs runs them, with 1, 1000 and
// 10000 messages waiting.
func TestProbeParts(t *testing.T) {
	db, err := honker.Open(filepath.Join(t.TempDir(), "q.db"), os.Getenv("HONKER_EXT"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	raw := db.Raw()
	raw.SetMaxOpenConns(1)
	const sweep = `DELETE FROM _honker_live
         WHERE queue = ?1
           AND attempts >= max_attempts
           AND (expires_at IS NULL OR expires_at > unixepoch())
           AND (
             (state = 'pending' AND run_at <= unixepoch())
             OR (state = 'processing' AND claim_expires_at < unixepoch())
           )
         RETURNING id`
	const claim = `UPDATE _honker_live
         SET state = 'processing', worker_id = 'w', claim_expires_at = unixepoch() + 300, attempts = attempts + 1
         WHERE id IN (
           SELECT id FROM _honker_live
           WHERE queue = ?1
             AND state IN ('pending', 'processing')
             AND attempts < max_attempts
             AND (expires_at IS NULL OR expires_at > unixepoch())
             AND ((state = 'pending' AND run_at <= unixepoch())
               OR (state = 'processing' AND claim_expires_at < unixepoch()))
           ORDER BY priority DESC, run_at ASC, id ASC
           LIMIT 1
         )
         RETURNING id`
	const rounds = 300
	for _, depth := range []int{1, 1000, 10000} {
		name := fmt.Sprint("d", depth)
		q := db.Queue(name, honker.QueueOptions{MaxAttempts: 10})
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for range depth {
			if _, err := q.EnqueueTx(tx, body, honker.EnqueueOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		var tSweep, tClaim time.Duration
		for range rounds {
			t0 := time.Now()
			rows, err := raw.Query(sweep, name)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
			}
			rows.Close()
			t1 := time.Now()
			var id int64
			if err := raw.QueryRow(claim, name).Scan(&id); err != nil {
				t.Fatal(err)
			}
			t2 := time.Now()
			if _, err := raw.Exec(`DELETE FROM _honker_live WHERE id = ?`, id); err != nil {
				t.Fatal(err)
			}
			if _, err := q.Enqueue(body, honker.EnqueueOptions{}); err != nil {
				t.Fatal(err)
			}
			tSweep += t1.Sub(t0)
			tClaim += t2.Sub(t1)
		}
		fmt.Printf("depth %5d: the sweep for messages out of attempts %v, the claim itself %v\n", depth, tSweep/rounds, tClaim/rounds)
	}
}
