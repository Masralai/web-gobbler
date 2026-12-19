//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/Masralai/web-gobbler/internal/queue"
	"github.com/Masralai/web-gobbler/internal/store"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func TestV2IdempotencyRace(t *testing.T) { // spec §10 #8
	ctx := context.Background()
	key := "race-" + uuid.New().String()
	const n = 8
	type res struct {
		id       uuid.UUID
		conflict bool
		err      error
	}
	ch := make(chan res, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			job := &store.V2Job{Kind: store.KindCrawl, URL: "https://example.com/race", Request: json.RawMessage(`{"url":"https://example.com/race"}`)}
			id, conflict, err := testStore.CreateV2JobWithIdempotency(ctx, job, key)
			ch <- res{id: id, conflict: conflict, err: err}
		}(i)
	}
	wg.Wait()
	close(ch)
	var winner uuid.UUID
	conflicts := 0
	for r := range ch {
		if r.err != nil {
			t.Fatalf("err: %v", r.err)
		}
		if r.conflict {
			conflicts++
			continue
		}
		if winner != uuid.Nil && winner != r.id {
			t.Fatalf("multiple winners %s %s", winner, r.id)
		}
		winner = r.id
	}
	if winner == uuid.Nil {
		t.Fatal("no winner")
	}
	if conflicts != n-1 {
		t.Fatalf("conflicts=%d want %d", conflicts, n-1)
	}
}

func TestV2OrphanOutboxDispatch(t *testing.T) { // spec §10 #8
	ctx := context.Background()
	stream := "jobs:default"
	group := "test-orphan-" + uuid.NewString()[:8]
	if err := testQueue.EnsureGroup(ctx, stream, group); err != nil {
		t.Fatalf("EnsureGroup: %v", err)
	}
	job := &store.V2Job{Kind: store.KindCrawl, URL: "https://example.com/orphan", Request: json.RawMessage(`{"url":"https://example.com/orphan"}`)}
	payload, _ := json.Marshal(queue.StreamPayload{JobID: uuid.New().String(), Kind: store.KindCrawl, URL: job.URL})
	_, err := testStore.CreateV2JobQueued(ctx, job, store.OutboxEntry{Stream: stream, Payload: payload})
	if err != nil {
		t.Fatalf("CreateV2JobQueued: %v", err)
	}
	// simulate dispatcher: claim+publish+mark sent
	rows, err := testStore.ClaimOutbox(ctx, 100, 30*time.Second)
	if err != nil {
		t.Fatalf("ClaimOutbox: %v", err)
	}
	published := 0
	for _, r := range rows {
		var p queue.StreamPayload
		if err := json.Unmarshal(r.Payload, &p); err != nil {
			_ = testStore.MarkOutboxSent(ctx, r.ID)
			continue
		}
		if p.URL != job.URL {
			_ = testStore.ReleaseOutboxClaim(ctx, r.ID)
			continue
		}
		if err := testQueue.PublishStream(ctx, r.Stream, p); err != nil {
			t.Fatalf("PublishStream: %v", err)
		}
		if err := testStore.MarkOutboxSent(ctx, r.ID); err != nil {
			t.Fatalf("MarkOutboxSent: %v", err)
		}
		published++
	}
	if published == 0 {
		t.Fatal("expected orphan outbox row to be dispatched")
	}
	msgs, err := testQueue.ReadGroup(ctx, stream, group, "c1", 10, 2*time.Second)
	if err != nil {
		t.Fatalf("ReadGroup: %v", err)
	}
	found := false
	for _, m := range msgs {
		if m.Payload.URL == job.URL {
			found = true
			_ = testQueue.Ack(ctx, stream, group, m.ID)
		}
	}
	if !found {
		t.Fatalf("expected dispatched message for %s, got %+v", job.URL, msgs)
	}
}

func TestV2OutboxClaimSingleDispatcher(t *testing.T) { // ponytail: concurrent dispatchers don't double-claim same row
	ctx := context.Background()
	job := &store.V2Job{Kind: store.KindCrawl, URL: "https://example.com/claim-" + uuid.NewString(), Request: json.RawMessage(`{"url":"https://example.com/claim"}`)}
	payload, _ := json.Marshal(queue.StreamPayload{JobID: uuid.New().String(), Kind: store.KindCrawl, URL: job.URL})
	_, err := testStore.CreateV2JobQueued(ctx, job, store.OutboxEntry{Stream: queue.StreamDefault, Payload: payload})
	if err != nil {
		t.Fatalf("CreateV2JobQueued: %v", err)
	}
	const n = 4
	type res struct{ ids []int64 }
	ch := make(chan res, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rows, err := testStore.ClaimOutbox(ctx, 100, 30*time.Second)
			if err != nil {
				t.Errorf("ClaimOutbox: %v", err)
				return
			}
			r := res{}
			for _, row := range rows {
				var p queue.StreamPayload
				_ = json.Unmarshal(row.Payload, &p)
				if p.URL == job.URL {
					r.ids = append(r.ids, row.ID)
				} else {
					_ = testStore.ReleaseOutboxClaim(ctx, row.ID)
				}
			}
			ch <- r
		}()
	}
	wg.Wait()
	close(ch)
	seen := map[int64]int{}
	for r := range ch {
		for _, id := range r.ids {
			seen[id]++
			_ = testStore.MarkOutboxSent(ctx, id)
		}
	}
	if len(seen) != 1 {
		t.Fatalf("expected exactly 1 claimed outbox row, got %v", seen)
	}
	for id, c := range seen {
		if c != 1 {
			t.Fatalf("outbox id %d claimed %d times", id, c)
		}
	}
}

func TestV2ReaperRequeuesExpiredLease(t *testing.T) { // spec §10 #8
	ctx := context.Background()
	job := &store.V2Job{Kind: store.KindCrawl, URL: "https://example.com/reap", Request: json.RawMessage(`{"url":"https://example.com/reap"}`)}
	id, err := testStore.CreateV2Job(ctx, job)
	if err != nil {
		t.Fatalf("CreateV2Job: %v", err)
	}
	claimed, err := testStore.SetV2Processing(ctx, id)
	if err != nil || !claimed {
		t.Fatalf("SetV2Processing claimed=%v err=%v", claimed, err)
	}
	// force lease expiry
	if _, err := testStore.Pool().Exec(ctx, `UPDATE jobs SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, id); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	reaped, err := testStore.ReapV2Leases(ctx)
	if err != nil {
		t.Fatalf("ReapV2Leases: %v", err)
	}
	found := false
	for _, r := range reaped {
		if r.ID == id {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected job %s in reaped list: %+v", id, reaped)
	}
	got, err := testStore.GetV2Job(ctx, id)
	if err != nil {
		t.Fatalf("GetV2Job: %v", err)
	}
	if got.Status != "queued" {
		t.Fatalf("status=%s want queued", got.Status)
	}
}

func TestV2CrashAfterDequeueAutoClaim(t *testing.T) { // spec §10 #8
	ctx := context.Background()
	stream := "jobs:default"
	group := "test-crash-" + uuid.NewString()[:8]
	consumerA := "a-" + uuid.NewString()[:6]
	consumerB := "b-" + uuid.NewString()[:6]
	if err := testQueue.EnsureGroup(ctx, stream, group); err != nil {
		t.Fatalf("EnsureGroup: %v", err)
	}
	payload := queue.StreamPayload{JobID: uuid.New().String(), Kind: store.KindPage, URL: "https://example.com/crash-" + uuid.NewString()}
	if err := testQueue.PublishStream(ctx, stream, payload); err != nil {
		t.Fatalf("PublishStream: %v", err)
	}
	msgs, err := testQueue.ReadGroup(ctx, stream, group, consumerA, 10, 2*time.Second)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("ReadGroup msgs=%+v err=%v", msgs, err)
	}
	targetID := ""
	for _, m := range msgs {
		if m.Payload.JobID == payload.JobID {
			targetID = m.ID
		} else {
			_ = testQueue.Ack(ctx, stream, group, m.ID)
		}
	}
	if targetID == "" {
		t.Fatalf("target message not read: %+v", msgs)
	}
	// crash after dequeue: no ack.
	time.Sleep(5 * time.Millisecond)
	claimed, err := testQueue.AutoClaim(ctx, stream, group, consumerB, 1*time.Millisecond, 20)
	if err != nil {
		t.Fatalf("AutoClaim: %v", err)
	}
	found := false
	for _, m := range claimed {
		if m.Payload.JobID == payload.JobID || m.ID == targetID {
			found = true
		}
		_ = testQueue.Ack(ctx, stream, group, m.ID)
	}
	if !found {
		pending, err := testQueue.Client().XPendingExt(ctx, &redis.XPendingExtArgs{Stream: stream, Group: group, Start: "-", End: "+", Count: 50}).Result()
		if err != nil {
			t.Fatalf("XPENDING: %v; claimed=%+v", err, claimed)
		}
		for _, pe := range pending {
			if pe.ID == targetID {
				found = true
			}
			_ = testQueue.Ack(ctx, stream, group, pe.ID)
		}
	}
	if !found {
		t.Fatalf("expected crashed message pending/reclaimed for job %s id %s, got claimed=%+v", payload.JobID, targetID, claimed)
	}
}
