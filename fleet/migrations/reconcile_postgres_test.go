package migrations

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
)

const (
	reconcileEpoch uint64 = 8
	reconcileLocal        = "reconcile-fixture"
	reconcileRef          = " Cut ' café Ω\t"
)

// Здесь проверяется только хранилище. Синтетический владелец заранее фиксирует
// исходные полномочия и раздельно подтверждает оба доказательства. ApplyUsage
// здесь проверяет семантику SQL, а не доступ прежнего издателя к приёму usage.
func TestPostgres17Reconciliation(t *testing.T) {
	if os.Getenv("FLEET_TEST_POSTGRES") != "1" {
		t.Skip("для локального PostgreSQL 17 задайте FLEET_TEST_POSTGRES=1")
	}
	pg := startPostgres17(t)
	script, err := RegisteredBootstrapSQL()
	if err != nil {
		t.Fatal(err)
	}
	start := func(t *testing.T, name string) reconcileFixture {
		t.Helper()
		db := pg.createDB(t, "fleet_reconcile_"+name)
		pg.must(t, db, script)
		f := reconcileFixture{
			pg: pg, db: db, sub: escrowID(1001), now: time.Unix(1_800_000_000, 123).UTC(),
			issuer: accounting.Issuer{Chain: escrowID(1002), Node: escrowID(1003), Assignment: escrowID(1004), Generation: 9, Incarnation: escrowID(1005)},
		}
		f.pool, f.store = f.open(t)
		reconcileWant(t, "создание конечного счёта", f.store.Open(t.Context(), f.sub, reconcileEpoch, accounting.Quota{Bytes: 100}, 0), nil)
		f.a = f.claim(t, f.store, 1010, 40, f.now).Grant
		// Б истекает позже А, но оба используют один поток.
		f.b = f.claim(t, f.store, 1011, 60, f.now.Add(time.Minute)).Grant
		if f.a.ID == "" || f.a.Amount != 40 || f.b.ID == "" || f.b.Amount != 60 || f.a.ID == f.b.ID {
			t.Fatal("стенд не выдал два независимых гранта 40 и 60")
		}
		return f
	}

	t.Run("stop_checkpoint_release_and_lost_reply", func(t *testing.T) {
		f := start(t, "lost")
		e1 := reconcileEvent(f.a, 1, 10)
		f.apply(t, f.store, 1, nil, e1)
		f.balance(t, "100|10|90|0|0")
		f.grant(t, f.a, 10, false, false, false, false, "")
		f.grant(t, f.b, 0, false, false, false, false, "")
		f.stream(t, f.issuer, 1, e1)
		pending := f.claim(t, f.store, 1012, 1, f.now.Add(2*time.Minute))
		if pending != (accounting.ClaimResult{Pending: true}) {
			t.Fatal("исчерпанная ёмкость должна дать pending")
		}
		pendingRow := f.pendingRow(t, 1012)
		scope, stop, cp := f.evidence(1, 14)
		before := f.snapshot(t)
		reconcileWant(t, "без доказательств", f.store.Reconcile(t.Context(), scope), accounting.ErrConflict)
		f.unchanged(t, before)

		f.loseReply(t, func(s *pgstore.Store) error { return s.RecordStop(t.Context(), scope, stop) })
		reconcileClose(t, f.pool)
		f.balance(t, "100|10|60|30|0")
		f.grant(t, f.a, 10, true, false, true, false, "")
		freshPool, fresh := f.open(t)
		stopped := f.snapshot(t)
		reconcileWant(t, "повтор stop после потери ответа", fresh.RecordStop(t.Context(), scope, stop), nil)
		reconcileWant(t, "только stop", fresh.Reconcile(t.Context(), scope), accounting.ErrConflict)
		f.unchanged(t, stopped)
		reconcileClose(t, freshPool)

		f.loseReply(t, func(s *pgstore.Store) error { return s.RecordFinalCheckpoint(t.Context(), scope, cp) })
		f.balance(t, "100|14|60|26|0")
		f.grant(t, f.a, 14, true, false, true, true, "1")
		checkpointed := f.snapshot(t)
		cpPool, cpStore := f.open(t)
		reconcileWant(t, "повтор checkpoint после потери ответа", cpStore.RecordFinalCheckpoint(t.Context(), scope, cp), nil)
		f.unchanged(t, checkpointed)
		reconcileClose(t, cpPool)
		f.loseReply(t, func(s *pgstore.Store) error { return s.Reconcile(t.Context(), scope) })
		f.balance(t, "100|14|60|0|26")
		f.grant(t, f.a, 14, true, true, true, true, "1")
		f.grant(t, f.b, 0, false, false, false, false, "")
		f.stream(t, f.issuer, 1, e1)
		closed := f.snapshot(t)
		_, reopened := f.open(t)
		for range 2 {
			reconcileWant(t, "повтор закрытия", reopened.Reconcile(t.Context(), scope), nil)
			reconcileWant(t, "повтор stop после закрытия", reopened.RecordStop(t.Context(), scope, stop), nil)
			reconcileWant(t, "повтор checkpoint после закрытия", reopened.RecordFinalCheckpoint(t.Context(), scope, cp), nil)
		}
		reconcileWant(t, "expiry уже закрытого А", reopened.QuarantineExpired(t.Context(), f.sub, reconcileEpoch, f.a.NotAfter), nil)
		pendingScope := scope
		pendingScope.GrantID = escrowID(1012) // Ключ pending — не ID гранта.
		reconcileWant(t, "pending не является грантом", reopened.Reconcile(t.Context(), pendingScope), accounting.ErrScope)
		if got := f.claimReplay(t, reopened, 1010, 40); got != (accounting.ClaimResult{Grant: f.a}) {
			t.Fatal("изменился исходный receipt закрытого А")
		}
		if got := f.claimReplay(t, reopened, 1011, 60); got != (accounting.ClaimResult{Grant: f.b}) {
			t.Fatal("изменился receipt Б")
		}
		if got := f.claimReplay(t, reopened, 1012, 1); got != pending || f.pendingRow(t, 1012) != pendingRow {
			t.Fatal("изменился pending receipt или его строка")
		}
		f.unchanged(t, closed)
	})

	t.Run("expiry_then_stop_accepts_delayed_usage", func(t *testing.T) {
		f := start(t, "expiry")
		e1, e2 := reconcileEvent(f.a, 1, 10), reconcileEvent(f.a, 2, 3)
		e2.ObservedAt = f.a.NotAfter.Add(-time.Nanosecond)
		f.apply(t, f.store, 1, nil, e1)
		scope, stop, cp := f.evidence(2, 14)
		for range 2 {
			reconcileWant(t, "классификация expiry", f.store.QuarantineExpired(t.Context(), f.sub, reconcileEpoch, f.a.NotAfter), nil)
			f.balance(t, "100|10|60|30|0")
		}
		f.grant(t, f.a, 10, true, false, false, false, "")
		reconcileWant(t, "stop после expiry", f.store.RecordStop(t.Context(), scope, stop), nil)
		f.balance(t, "100|10|60|30|0")
		f.apply(t, f.store, 2, nil, e2)
		f.balance(t, "100|13|60|27|0")
		f.grant(t, f.a, 13, true, false, true, false, "")
		reconcileWant(t, "checkpoint после запоздалого события", f.store.RecordFinalCheckpoint(t.Context(), scope, cp), nil)
		f.balance(t, "100|14|60|26|0")
		reconcileWant(t, "освобождение А", f.store.Reconcile(t.Context(), scope), nil)
		f.balance(t, "100|14|60|0|26")
		f.grant(t, f.a, 14, true, true, true, true, "2")
		f.grant(t, f.b, 0, false, false, false, false, "")
		f.stream(t, f.issuer, 2, e1, e2)
	})

	t.Run("checkpoint_first_at_zero_cut_with_later_sibling_ack", func(t *testing.T) {
		f := start(t, "zero_cut")
		b1 := reconcileEvent(f.b, 1, 5)
		f.apply(t, f.store, 1, nil, b1)
		scope, stop, cp := f.evidence(0, 0)
		before := f.snapshot(t)
		bad := cp
		bad.Consumed = 1
		reconcileWant(t, "положительный расход при нулевом cut", f.store.RecordFinalCheckpoint(t.Context(), scope, bad), accounting.ErrConflict)
		f.unchanged(t, before)
		reconcileWant(t, "нулевой исторический cut А", f.store.RecordFinalCheckpoint(t.Context(), scope, cp), nil)
		f.balance(t, "100|5|55|40|0")
		f.grant(t, f.a, 0, true, false, false, true, "0")
		checkpointed := f.snapshot(t)
		reconcileWant(t, "только checkpoint", f.store.Reconcile(t.Context(), scope), accounting.ErrConflict)
		other := stop
		other.Ref = strings.TrimSpace(stop.Ref)
		reconcileWant(t, "stop с несовпадающей ссылкой", f.store.RecordStop(t.Context(), scope, other), accounting.ErrConflict)
		for _, n := range []uint64{0, 1} {
			f.apply(t, f.store, 0, accounting.ErrConflict, reconcileEvent(f.a, 2, n))
		}
		f.unchanged(t, checkpointed)
		reconcileWant(t, "соответствующий stop", f.store.RecordStop(t.Context(), scope, stop), nil)
		reconcileWant(t, "освобождение А из карантина", f.store.Reconcile(t.Context(), scope), nil)
		f.balance(t, "100|5|55|0|40")
		f.grant(t, f.a, 0, true, true, true, true, "0")
		f.grant(t, f.b, 5, false, false, false, false, "")
		f.stream(t, f.issuer, 1, b1)
	})

	t.Run("checkpoint_bounds_and_exact_refs", func(t *testing.T) {
		f := start(t, "bounds")
		e1, e2, e3 := reconcileEvent(f.a, 1, 10), reconcileEvent(f.a, 2, 0), reconcileEvent(f.b, 3, 1)
		f.apply(t, f.store, 3, nil, e1, e2, e3)
		scope, stop, cp := f.evidence(2, 14)
		reconcileWant(t, "stop с непрозрачной UTF-8 ссылкой", f.store.RecordStop(t.Context(), scope, stop), nil)
		before := f.snapshot(t)
		for _, tc := range []struct {
			name   string
			cursor uint64
			used   uint64
			want   error
		}{
			{"до последнего нулевого события А", 1, 14, accounting.ErrConflict},
			{"выше durable ACK", 4, 14, accounting.ErrConflict},
			{"меньше уже потраченного", 2, 9, accounting.ErrConflict},
			{"больше номинала А", 2, 41, accounting.ErrConflict},
			{"переполнение курсора", uint64(math.MaxInt64) + 1, 14, accounting.ErrOverflow},
			{"переполнение расхода", 2, uint64(math.MaxInt64) + 1, accounting.ErrOverflow},
		} {
			bad := cp
			bad.Cursor, bad.Consumed = tc.cursor, tc.used
			reconcileWant(t, tc.name, f.store.RecordFinalCheckpoint(t.Context(), scope, bad), tc.want)
			f.unchanged(t, before)
		}
		for _, ref := range []string{"", "cut\x00", "cut\xff"} {
			bad := cp
			bad.Ref = ref
			reconcileWant(t, "некорректная ссылка checkpoint", f.store.RecordFinalCheckpoint(t.Context(), scope, bad), accounting.ErrInvalid)
			reconcileWant(t, "некорректная ссылка stop", f.store.RecordStop(t.Context(), scope, bad.StopEvidence), accounting.ErrInvalid)
			f.unchanged(t, before)
		}
		changedRefs := []string{
			strings.Replace(cp.Ref, "Cut", "cut", 1),
			strings.TrimSpace(cp.Ref),
			strings.Replace(cp.Ref, "é", "e\u0301", 1),
		}
		for _, ref := range changedRefs {
			bad := cp
			bad.Ref = ref
			reconcileWant(t, "побайтово другая ссылка", f.store.RecordFinalCheckpoint(t.Context(), scope, bad), accounting.ErrConflict)
			f.unchanged(t, before)
		}
		reconcileWant(t, "cut А на seq 2 при общем ACK 3", f.store.RecordFinalCheckpoint(t.Context(), scope, cp), nil)
		f.balance(t, "100|15|59|26|0")
		for _, closed := range []bool{false, true} {
			if closed {
				reconcileWant(t, "закрытие после принятого cut", f.store.Reconcile(t.Context(), scope), nil)
			}
			stable := f.snapshot(t)
			for _, ref := range changedRefs {
				bad := cp
				bad.Ref = ref
				reconcileWant(t, "изменённый stop", f.store.RecordStop(t.Context(), scope, bad.StopEvidence), accounting.ErrConflict)
				reconcileWant(t, "изменённый checkpoint ref", f.store.RecordFinalCheckpoint(t.Context(), scope, bad), accounting.ErrConflict)
			}
			for _, cut := range [][2]uint64{{3, 14}, {2, 15}} {
				bad := cp
				bad.Cursor, bad.Consumed = cut[0], cut[1]
				reconcileWant(t, "изменённый checkpoint cut", f.store.RecordFinalCheckpoint(t.Context(), scope, bad), accounting.ErrConflict)
			}
			f.unchanged(t, stable)
		}
		f.balance(t, "100|15|59|0|26")
		f.grant(t, f.a, 14, true, true, true, true, "2")
		f.grant(t, f.b, 1, false, false, false, false, "")
		f.stream(t, f.issuer, 3, e1, e2, e3)
	})

	t.Run("sealed_suffix_rolls_back_mixed_batch", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			db   string
			used bool
		}{{"existing_ack", "mixed", true}, {"provisional_cursor", "mixed_fresh", false}} {
			t.Run(tc.name, func(t *testing.T) {
				f := start(t, tc.db)
				e1 := reconcileEvent(f.a, 1, 10)
				var cursor, used uint64
				if tc.used {
					f.apply(t, f.store, 1, nil, e1)
					cursor, used = 1, 14
				}
				scope, stop, cp := f.evidence(cursor, used)
				reconcileWant(t, "stop", f.store.RecordStop(t.Context(), scope, stop), nil)
				reconcileWant(t, "checkpoint", f.store.RecordFinalCheckpoint(t.Context(), scope, cp), nil)
				reconcileWant(t, "закрытие", f.store.Reconcile(t.Context(), scope), nil)
				f.balance(t, fmt.Sprintf("100|%d|60|0|%d", used, 40-used))
				if !tc.used {
					// Искусственно моделируем восстановленный срез без пустого
					// курсора. Ни одного usage-события не было и не удаляется.
					f.stream(t, f.issuer, 0)
					f.pg.must(t, f.db, fmt.Sprintf(`DELETE FROM fleet_accounting.usage_cursor
WHERE chain_id = '%s' AND agent_incarnation = '%s' AND ack_seq = 0;`, f.issuer.Chain, f.issuer.Incarnation))
					f.stream(t, f.issuer, -1)
				}
				stable := f.snapshot(t)
				prefix := reconcileEvent(f.b, cursor+1, 3)
				for _, n := range []uint64{0, 1} {
					suffix := reconcileEvent(f.a, cursor+2, n)
					if tc.used {
						f.apply(t, f.store, 0, accounting.ErrConflict, e1, prefix, suffix)
					} else {
						f.apply(t, f.store, 0, accounting.ErrConflict, prefix, suffix)
					}
					f.unchanged(t, stable)
				}
				reconcileClose(t, f.pool)
				_, fresh := f.open(t)
				f.apply(t, fresh, cursor+1, nil, prefix)
				if tc.used {
					f.apply(t, fresh, 2, nil, e1) // Точный повтор возвращает текущий ACK.
					changed := e1
					changed.Up, changed.Down = 9, 1
					f.apply(t, fresh, 0, accounting.ErrConflict, changed)
					f.stream(t, f.issuer, 2, e1, prefix)
				} else {
					f.stream(t, f.issuer, 1, prefix)
				}
				f.balance(t, fmt.Sprintf("100|%d|57|0|%d", used+3, 40-used))
				f.grant(t, f.a, used, true, true, true, true, fmt.Sprint(cursor))
				f.grant(t, f.b, 3, false, false, false, false, "")
			})
		}
	})

	t.Run("scope_precedence_and_no_speculative_state", func(t *testing.T) {
		f := start(t, "scope")
		scope, stop, cp := f.evidence(1, 14)
		foreign := f
		foreign.sub = escrowID(1027)
		reconcileWant(t, "открытие контрольной подписки", f.store.Open(t.Context(), foreign.sub, reconcileEpoch, accounting.Quota{Bytes: 100}, 0), nil)
		foreignGrant := foreign.claim(t, f.store, 1028, 25, f.now).Grant
		if foreignGrant.ID == "" || foreignGrant.Amount != 25 {
			t.Fatal("грант контрольной подписки не выдан")
		}
		stable := f.snapshot(t)
		// Валидная область, но нет ни двух доказательств, ни durable ACK.
		reconcileWant(t, "неполный reconcile без курсора", f.store.Reconcile(t.Context(), scope), accounting.ErrConflict)
		f.unchanged(t, stable)
		reconcileWant(t, "checkpoint без курсора", f.store.RecordFinalCheckpoint(t.Context(), scope, cp), accounting.ErrConflict)
		f.unchanged(t, stable)

		// Не должно быть ожидания чужого grant даже при неверном поколении.
		release := f.holdRow(t, fmt.Sprintf(`SELECT id FROM fleet_accounting.byte_grant WHERE id = '%s' FOR UPDATE`, foreignGrant.ID))
		defer release()
		for _, tc := range []struct {
			name string
			edit func(*pgstore.ReconciliationScope)
			want error
		}{
			{"неизвестный грант и чужое поколение", func(s *pgstore.ReconciliationScope) { s.GrantID = escrowID(1020); s.Issuer.Generation++ }, accounting.ErrScope},
			{"чужой грант и поколение", func(s *pgstore.ReconciliationScope) { s.GrantID = foreignGrant.ID; s.Issuer.Generation++ }, accounting.ErrScope},
			{"несуществующая подписка", func(s *pgstore.ReconciliationScope) { s.Subscription = escrowID(1021) }, accounting.ErrScope},
			{"чужая подписка", func(s *pgstore.ReconciliationScope) { s.Subscription = foreign.sub }, accounting.ErrScope},
			{"чужая цепочка и инкарнация", func(s *pgstore.ReconciliationScope) {
				s.Issuer.Chain = escrowID(1022)
				s.Issuer.Incarnation = escrowID(1023)
			}, accounting.ErrScope},
			{"чужой узел и поколение", func(s *pgstore.ReconciliationScope) { s.Issuer.Node = escrowID(1024); s.Issuer.Generation++ }, accounting.ErrScope},
			{"устаревшее назначение", func(s *pgstore.ReconciliationScope) { s.Issuer.Assignment = escrowID(1025) }, accounting.ErrStale},
			{"устаревшее поколение", func(s *pgstore.ReconciliationScope) { s.Issuer.Generation++ }, accounting.ErrStale},
			{"устаревшая инкарнация", func(s *pgstore.ReconciliationScope) { s.Issuer.Incarnation = escrowID(1026) }, accounting.ErrStale},
			{"устаревшая эпоха", func(s *pgstore.ReconciliationScope) { s.Epoch++ }, accounting.ErrStale},
		} {
			wrong := scope
			tc.edit(&wrong)
			matching := accounting.StopEvidence{GrantID: wrong.GrantID, Issuer: wrong.Issuer, Epoch: wrong.Epoch, Ref: stop.Ref}
			badCP := cp
			badCP.StopEvidence = matching
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			gotStop := f.store.RecordStop(ctx, wrong, matching)
			gotCP := f.store.RecordFinalCheckpoint(ctx, wrong, badCP)
			gotClose := f.store.Reconcile(ctx, wrong)
			cancel()
			reconcileWant(t, tc.name+"/stop", gotStop, tc.want)
			reconcileWant(t, tc.name+"/checkpoint", gotCP, tc.want)
			reconcileWant(t, tc.name+"/reconcile", gotClose, tc.want)
			f.unchanged(t, stable)
		}
		release()

		// Несовпадение только proof fence разрешается чтением, в том числе
		// при занятом курсоре. Внешняя область при этом не переопределяется.
		f.apply(t, f.store, 1, nil, reconcileEvent(f.a, 1, 10))
		unlocked := f.snapshot(t)
		releaseCursor := f.holdCursor(t)
		defer releaseCursor()
		for _, id := range []string{escrowID(1020), foreignGrant.ID} {
			wrong, wrongCP := scope, cp
			wrong.GrantID, wrongCP.GrantID = id, id
			wrong.Issuer.Generation++
			wrongCP.Issuer = wrong.Issuer
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			gotStop := f.store.RecordStop(ctx, wrong, wrongCP.StopEvidence)
			gotCP := f.store.RecordFinalCheckpoint(ctx, wrong, wrongCP)
			gotClose := f.store.Reconcile(ctx, wrong)
			cancel()
			reconcileWant(t, "stop чужого гранта не ждёт курсор", gotStop, accounting.ErrScope)
			reconcileWant(t, "checkpoint чужого гранта не ждёт курсор", gotCP, accounting.ErrScope)
			reconcileWant(t, "reconcile чужого гранта не ждёт курсор", gotClose, accounting.ErrScope)
		}
		for _, tc := range []struct {
			name string
			edit func(*accounting.StopEvidence)
			want error
		}{
			{"grant", func(p *accounting.StopEvidence) { p.GrantID = f.b.ID; p.Issuer.Generation++ }, accounting.ErrScope},
			{"chain", func(p *accounting.StopEvidence) { p.Issuer.Chain = escrowID(1022) }, accounting.ErrScope},
			{"node", func(p *accounting.StopEvidence) { p.Issuer.Node = escrowID(1024) }, accounting.ErrScope},
			{"assignment", func(p *accounting.StopEvidence) { p.Issuer.Assignment = escrowID(1025) }, accounting.ErrStale},
			{"generation", func(p *accounting.StopEvidence) { p.Issuer.Generation++ }, accounting.ErrStale},
			{"incarnation", func(p *accounting.StopEvidence) { p.Issuer.Incarnation = escrowID(1026) }, accounting.ErrStale},
			{"epoch", func(p *accounting.StopEvidence) { p.Epoch++ }, accounting.ErrStale},
		} {
			badCP := cp
			tc.edit(&badCP.StopEvidence)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			gotStop := f.store.RecordStop(ctx, scope, badCP.StopEvidence)
			gotCP := f.store.RecordFinalCheckpoint(ctx, scope, badCP)
			cancel()
			reconcileWant(t, "несовпадающий proof/stop/"+tc.name, gotStop, tc.want)
			reconcileWant(t, "несовпадающий proof/checkpoint/"+tc.name, gotCP, tc.want)
		}
		absent, staleProof := scope, cp
		absent.Subscription = escrowID(1021)
		staleProof.Issuer.Generation++
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		gotStop := f.store.RecordStop(ctx, absent, staleProof.StopEvidence)
		gotCP := f.store.RecordFinalCheckpoint(ctx, absent, staleProof)
		cancel()
		reconcileWant(t, "read-only stop: scope раньше stale", gotStop, accounting.ErrScope)
		reconcileWant(t, "read-only checkpoint: scope раньше stale", gotCP, accounting.ErrScope)
		releaseCursor()
		f.unchanged(t, unlocked)
	})

	t.Run("alien_cursor_and_replay_fence", func(t *testing.T) {
		f := start(t, "alien")
		scope, stop, cp := f.evidence(1, 14)
		other := f
		other.sub = escrowID(1030)
		other.issuer.Assignment = escrowID(1031)
		other.issuer.Incarnation = escrowID(1032)
		other.issuer.Generation++
		reconcileWant(t, "счёт чужого потока", f.store.Open(t.Context(), other.sub, reconcileEpoch, accounting.Quota{Bytes: 100}, 0), nil)
		g := other.claim(t, f.store, 1033, 25, f.now).Grant
		if g.ID == "" || g.Amount != 25 {
			t.Fatal("грант контрольного потока не выдан")
		}
		eOther := reconcileEvent(g, 1, 2)
		other.apply(t, f.store, 1, nil, eOther)
		stable := f.snapshot(t)
		reconcileWant(t, "чужой ACK=1 не подтверждает cut А", f.store.RecordFinalCheckpoint(t.Context(), scope, cp), accounting.ErrConflict)
		wrong, wrongCP := scope, cp
		wrong.Issuer, wrongCP.Issuer = other.issuer, other.issuer
		reconcileWant(t, "издатель другого потока не владеет А", f.store.RecordFinalCheckpoint(t.Context(), wrong, wrongCP), accounting.ErrStale)
		f.unchanged(t, stable)
		f.stream(t, f.issuer, -1)
		other.stream(t, other.issuer, 1, eOther)

		e1 := reconcileEvent(f.a, 1, 10)
		f.apply(t, f.store, 1, nil, e1)
		reconcileWant(t, "собственный ACK=1", f.store.RecordFinalCheckpoint(t.Context(), scope, cp), nil)
		reconcileWant(t, "stop", f.store.RecordStop(t.Context(), scope, stop), nil)
		reconcileWant(t, "reconcile", f.store.Reconcile(t.Context(), scope), nil)
		f.balance(t, "100|14|60|0|26")
		other.balance(t, "100|2|23|0|75")
		f.stream(t, f.issuer, 1, e1)
		other.stream(t, other.issuer, 1, eOther)
		// Только fixture: устаревшая привязка курсора в восстановленном срезе.
		f.pg.must(t, f.db, fmt.Sprintf(`UPDATE fleet_accounting.usage_cursor SET assignment_generation = assignment_generation + 1
WHERE chain_id = '%s' AND agent_incarnation = '%s';`, f.issuer.Chain, f.issuer.Incarnation))
		stable = f.snapshot(t)
		_, fresh := f.open(t)
		reconcileWant(t, "курсор проверяется до повтора stop", fresh.RecordStop(t.Context(), scope, stop), accounting.ErrStale)
		reconcileWant(t, "курсор проверяется до повтора checkpoint", fresh.RecordFinalCheckpoint(t.Context(), scope, cp), accounting.ErrStale)
		reconcileWant(t, "курсор проверяется до повтора reconcile", fresh.Reconcile(t.Context(), scope), accounting.ErrStale)
		f.unchanged(t, stable)
	})

	t.Run("unlimited_usage_is_independent", func(t *testing.T) {
		f := start(t, "unlimited")
		unlimited := escrowID(1040)
		reconcileWant(t, "открытие unlimited", f.store.OpenUnlimited(t.Context(), unlimited, reconcileEpoch, 7), nil)
		u := f.usageScope()
		u.Bindings["unlimited"] = pgstore.UsageBinding{Subscription: unlimited, Epochs: []uint64{reconcileEpoch}, UnlimitedEpochs: []uint64{reconcileEpoch}}
		e1 := accounting.Event{Seq: 1, Subscription: unlimited, LocalCredential: "unlimited", Epoch: reconcileEpoch, Up: 3, ObservedAt: f.now}
		store := f.store
		scope, stop, cp := f.evidence(0, 0) // У А нет событий, хотя общий ACK станет больше нуля.
		appendUsage := func(ack uint64, es ...accounting.Event) {
			t.Helper()
			got, err := store.ApplyUsage(t.Context(), u, f.batch(es...))
			reconcileAck(t, got, err, ack, nil)
		}
		appendUsage(1, e1)
		bad := scope
		bad.Subscription = unlimited
		before := f.snapshot(t)
		reconcileWant(t, "unlimited не владеет конечным грантом", store.Reconcile(t.Context(), bad), accounting.ErrScope)
		f.unchanged(t, before)
		reconcileWant(t, "stop конечного гранта", store.RecordStop(t.Context(), scope, stop), nil)
		reconcileWant(t, "checkpoint конечного гранта", store.RecordFinalCheckpoint(t.Context(), scope, cp), nil)
		reconcileWant(t, "закрытие конечного гранта", store.Reconcile(t.Context(), scope), nil)
		e2 := e1
		e2.Seq, e2.Up, e2.Down = 2, 0, 4
		appendUsage(2, e1, e2)
		appendUsage(2, e1)
		other := f
		other.sub = unlimited
		other.balance(t, "|14|0|0|")
		f.balance(t, "100|0|60|0|40")
		f.stream(t, f.issuer, 2, e1, e2)
		if f.pg.must(t, f.db, fmt.Sprintf(`SELECT count(*) FROM fleet_accounting.byte_grant WHERE subscription_id = '%s';`, unlimited)) != "0" {
			t.Fatal("unlimited породил строку гранта")
		}
	})

	t.Run("usage_first_then_checkpoint_conflicts", func(t *testing.T) {
		f := start(t, "usage_first")
		e1, e2 := f.raceInputs(t)
		scope, _, cp := f.evidence(1, 14)
		f.apply(t, f.store, 2, nil, e2)
		stable := f.snapshot(t)
		reconcileWant(t, "новое событие делает cut 1 устаревшим", f.store.RecordFinalCheckpoint(t.Context(), scope, cp), accounting.ErrConflict)
		f.unchanged(t, stable)
		f.checkHistory(t, false, e1, e2)
	})

	t.Run("checkpoint_first_then_usage_conflicts", func(t *testing.T) {
		f := start(t, "checkpoint_first")
		e1, e2 := f.raceInputs(t)
		scope, _, cp := f.evidence(1, 14)
		reconcileWant(t, "checkpoint на seq 1", f.store.RecordFinalCheckpoint(t.Context(), scope, cp), nil)
		stable := f.snapshot(t)
		f.apply(t, f.store, 0, accounting.ErrConflict, e2)
		f.unchanged(t, stable)
		f.checkHistory(t, true, e1, e2)
	})

	t.Run("concurrent_usage_checkpoint_and_reconcile", func(t *testing.T) {
		f := start(t, "concurrent")
		e1, e2 := f.raceInputs(t)
		scope, stop, cp := f.evidence(1, 14)
		poolA, a := f.open(t)
		poolB, b := f.open(t)
		var ack uint64
		var usageErr, cpErr error
		f.compete(t, 1, 1, func(ctx context.Context, i int) {
			if i == 0 {
				ack, usageErr = a.ApplyUsage(ctx, f.usageScope(), f.batch(e2))
			} else {
				cpErr = b.RecordFinalCheckpoint(ctx, scope, cp)
			}
		})
		switch {
		case cpErr == nil:
			reconcileAck(t, ack, usageErr, 0, accounting.ErrConflict)
			f.checkHistory(t, true, e1, e2)
		case cpErr == accounting.ErrConflict:
			reconcileAck(t, ack, usageErr, 2, nil)
			f.checkHistory(t, false, e1, e2)
			cp.Cursor = 2 // Другой, независимо подтверждённый cut победившей истории.
			reconcileWant(t, "checkpoint на seq 2", f.store.RecordFinalCheckpoint(t.Context(), scope, cp), nil)
		default:
			t.Fatalf("гонка checkpoint не дала ни успеха, ни конфликта (тип ошибки %T)", cpErr)
		}
		reconcileWant(t, "stop перед гонкой reconcile", f.store.RecordStop(t.Context(), scope, stop), nil)
		f.balance(t, "100|14|60|26|0")
		var errs [2]error
		stores := [2]*pgstore.Store{a, b}
		f.compete(t, 0, 2, func(ctx context.Context, i int) {
			errs[i] = stores[i].Reconcile(ctx, scope)
		})
		reconcileWant(t, "первый конкурентный reconcile", errs[0], nil)
		reconcileWant(t, "второй конкурентный reconcile", errs[1], nil)
		reconcileClose(t, poolA)
		reconcileClose(t, poolB)
		f.balance(t, "100|14|60|0|26")
		f.grant(t, f.a, 14, true, true, true, true, fmt.Sprint(cp.Cursor))
		f.grant(t, f.b, 0, false, false, false, false, "")
		if cp.Cursor == 1 {
			f.stream(t, f.issuer, 1, e1)
		} else {
			f.stream(t, f.issuer, 2, e1, e2)
		}
	})

	t.Run("suppressed_and_failed_writes_roll_back", func(t *testing.T) {
		f := start(t, "faults")
		scope, stop, cp := f.evidence(1, 14)
		fault := func(table, predicate, action string, call func(*pgstore.Store) error) {
			t.Helper()
			// nextval не откатывается вместе с UPDATE; обычная sequence видна другим сессиям.
			const faultHits = `SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM fleet_accounting.fixture_reconcile_fault_hits;`
			// Все фрагменты SQL здесь — константы теста либо UUID из fixture.
			f.pg.must(t, f.db, fmt.Sprintf(`CREATE SEQUENCE fleet_accounting.fixture_reconcile_fault_hits INCREMENT BY 1 START WITH 1 CACHE 1;
CREATE FUNCTION fleet_accounting.fixture_reconcile_fault() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF %s THEN
        PERFORM pg_catalog.nextval('fleet_accounting.fixture_reconcile_fault_hits'::pg_catalog.regclass);
        %s;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER fixture_reconcile_fault BEFORE UPDATE ON fleet_accounting.%s
FOR EACH ROW EXECUTE FUNCTION fleet_accounting.fixture_reconcile_fault();`, predicate, action, table))
			stable := f.snapshot(t)
			pool, writer := f.open(t)
			if got := f.pg.must(t, f.db, faultHits); got != "0" {
				t.Fatalf("срабатывания %s (%s) до вызова: %q, ожидается 0", table, action, got)
			}
			reconcileWant(t, "сбой записи "+table, call(writer), accounting.ErrUnavailable)
			reconcileClose(t, pool)
			// pg.must поднимает отдельную серверную сессию; не проверяем
			// транзакцию через соединение отказавшего писателя.
			f.unchanged(t, stable)
			if got := f.pg.must(t, f.db, faultHits); got != "1" {
				t.Fatalf("срабатывания %s (%s) после отказа: %q, ожидается 1", table, action, got)
			}
			f.pg.must(t, f.db, fmt.Sprintf(`DROP TRIGGER fixture_reconcile_fault ON fleet_accounting.%s;
DROP FUNCTION fleet_accounting.fixture_reconcile_fault();
DROP SEQUENCE fleet_accounting.fixture_reconcile_fault_hits;`, table))
			_, retry := f.open(t)
			reconcileWant(t, "тот же запрос после снятия сбоя", call(retry), nil)
		}
		fault("byte_grant", fmt.Sprintf("NEW.id = '%s'", f.a.ID), "RETURN NULL", func(s *pgstore.Store) error {
			return s.RecordStop(t.Context(), scope, stop)
		})
		f.balance(t, "100|0|60|40|0")
		f.stream(t, f.issuer, 0)
		e1 := reconcileEvent(f.a, 1, 10)
		f.apply(t, f.store, 1, nil, e1)
		f.balance(t, "100|10|60|30|0")
		fault("ledger", fmt.Sprintf("NEW.subscription_id = '%s'", f.sub), "RAISE EXCEPTION 'fixture-only-reconcile-fault'", func(s *pgstore.Store) error {
			return s.RecordFinalCheckpoint(t.Context(), scope, cp)
		})
		f.balance(t, "100|14|60|26|0")
		f.grant(t, f.a, 14, true, false, true, true, "1")
		fault("ledger", fmt.Sprintf("NEW.subscription_id = '%s'", f.sub), "RETURN NULL", func(s *pgstore.Store) error {
			return s.Reconcile(t.Context(), scope)
		})
		f.balance(t, "100|14|60|0|26")
		f.grant(t, f.a, 14, true, true, true, true, "1")
		f.grant(t, f.b, 0, false, false, false, false, "")
		f.stream(t, f.issuer, 1, e1)
	})
}

type reconcileFixture struct {
	pg      postgresTest
	db, sub string
	now     time.Time
	issuer  accounting.Issuer
	pool    *sql.DB
	store   *pgstore.Store
	a, b    accounting.Receipt
}

func (f reconcileFixture) open(t *testing.T) (*sql.DB, *pgstore.Store) {
	t.Helper()
	pool := sql.OpenDB(usageFixtureConnector{fixtureConnector{f.pg, f.db}})
	t.Cleanup(func() { _ = pool.Close() })
	return pool, pgstore.New(pool)
}

func reconcileClose(t *testing.T, pool *sql.DB) {
	t.Helper()
	if err := pool.Close(); err != nil {
		t.Fatal("не удалось закрыть пул fixture")
	}
}

func reconcileWant(t *testing.T, step string, got, want error) {
	t.Helper()
	if got != want {
		// Не печатаем неизвестные ошибки: они могут содержать SQL или ссылку.
		for _, known := range []error{nil, accounting.ErrScope, accounting.ErrStale, accounting.ErrConflict, accounting.ErrInvalid, accounting.ErrOverflow, accounting.ErrUnavailable, context.DeadlineExceeded} {
			if got == known {
				t.Fatalf("%s: ошибка %v, ожидается %v", step, got, want)
			}
		}
		t.Fatalf("%s: неожиданный тип ошибки %T, ожидается %v", step, got, want)
	}
}

func (f reconcileFixture) claimRequest(key int, n uint64, allow bool) (pgstore.ClaimScope, accounting.ClaimRequest) {
	return pgstore.ClaimScope{Issuer: f.issuer, Policy: accounting.Policy{
		Subscription: f.sub, Epoch: reconcileEpoch, Quota: accounting.Quota{Bytes: 100}, AllowClaims: allow,
	}}, accounting.ClaimRequest{Subscription: f.sub, Epoch: reconcileEpoch, Key: escrowID(key), Desired: n}
}

func (f reconcileFixture) claim(t *testing.T, store *pgstore.Store, key int, n uint64, at time.Time) accounting.ClaimResult {
	t.Helper()
	cs, req := f.claimRequest(key, n, true)
	got, err := store.Claim(t.Context(), cs, req, at)
	reconcileWant(t, "claim fixture", err, nil)
	return got
}

func (f reconcileFixture) claimReplay(t *testing.T, store *pgstore.Store, key int, n uint64) accounting.ClaimResult {
	t.Helper()
	cs, req := f.claimRequest(key, n, false) // Не разрешаем новую выдачу.
	got, err := store.Claim(t.Context(), cs, req, f.now.Add(3*time.Hour))
	reconcileWant(t, "повтор исходного claim", err, nil)
	return got
}

func (f reconcileFixture) evidence(cursor, used uint64) (pgstore.ReconciliationScope, accounting.StopEvidence, accounting.FinalCheckpoint) {
	scope := pgstore.ReconciliationScope{Issuer: f.issuer, Subscription: f.sub, GrantID: f.a.ID, Epoch: reconcileEpoch}
	stop := accounting.StopEvidence{Issuer: f.issuer, GrantID: f.a.ID, Epoch: reconcileEpoch, Ref: reconcileRef}
	return scope, stop, accounting.FinalCheckpoint{StopEvidence: stop, Cursor: cursor, Consumed: used}
}

func (f reconcileFixture) usageScope() pgstore.UsageScope {
	return pgstore.UsageScope{Issuer: f.issuer, Bindings: map[string]pgstore.UsageBinding{
		reconcileLocal: {Subscription: f.sub, Epochs: []uint64{reconcileEpoch}},
	}}
}

func reconcileEvent(g accounting.Receipt, seq, n uint64) accounting.Event {
	return accounting.Event{Seq: seq, Subscription: g.Subscription, LocalCredential: reconcileLocal, Epoch: g.Epoch, GrantID: g.ID, Up: n, ObservedAt: g.NotBefore}
}

func (f reconcileFixture) batch(events ...accounting.Event) accounting.Batch {
	return accounting.Batch{Incarnation: f.issuer.Incarnation, FirstSeq: events[0].Seq, Events: events}
}

func (f reconcileFixture) apply(t *testing.T, store *pgstore.Store, wantACK uint64, wantErr error, events ...accounting.Event) {
	t.Helper()
	ack, err := store.ApplyUsage(t.Context(), f.usageScope(), f.batch(events...))
	reconcileAck(t, ack, err, wantACK, wantErr)
}

func reconcileAck(t *testing.T, gotACK uint64, gotErr error, wantACK uint64, wantErr error) {
	t.Helper()
	reconcileWant(t, "ApplyUsage", gotErr, wantErr)
	if gotACK != wantACK {
		t.Fatalf("ApplyUsage: ACK=%d, ожидается %d", gotACK, wantACK)
	}
}

func (f reconcileFixture) balance(t *testing.T, want string) {
	t.Helper()
	got := f.pg.must(t, f.db, fmt.Sprintf(`SELECT quota, spent, reserved, quarantined, quota - spent - reserved - quarantined
FROM fleet_accounting.ledger WHERE subscription_id = '%s' AND epoch = %d;`, f.sub, reconcileEpoch))
	if got != want {
		t.Fatalf("quota|spent|reserved|quarantined|available = %s, ожидается %s", got, want)
	}
}

func (f reconcileFixture) grant(t *testing.T, g accounting.Receipt, used uint64, quarantined, closed, stop, checkpoint bool, cursor string) {
	t.Helper()
	// Сравниваем байты ссылки, не печатая её и не требуя конкретного
	// представления text/bytea в столбце. NULL — отсутствие доказательства.
	got := f.pg.must(t, f.db, fmt.Sprintf(`SELECT used, quarantined, closed IS TRUE,
    CASE WHEN stop_ref IS NULL THEN false
         WHEN pg_typeof(stop_ref) = 'bytea'::regtype THEN stop_ref::text = chr(92) || 'x%x'
         ELSE encode(convert_to(stop_ref::text, 'UTF8'), 'hex') = '%x' END,
    CASE WHEN checkpoint_ref IS NULL THEN false
         WHEN pg_typeof(checkpoint_ref) = 'bytea'::regtype THEN checkpoint_ref::text = chr(92) || 'x%x'
         ELSE encode(convert_to(checkpoint_ref::text, 'UTF8'), 'hex') = '%x' END,
    stop_ref IS NOT NULL, checkpoint_ref IS NOT NULL, CASE WHEN checkpoint_ref IS NOT NULL THEN final_cursor END
FROM fleet_accounting.byte_grant WHERE id = '%s';`, reconcileRef, reconcileRef, reconcileRef, reconcileRef, g.ID))
	want := fmt.Sprintf("%d|%c|%c|%c|%c|%c|%c|%s", used, reconcileBool(quarantined), reconcileBool(closed),
		reconcileBool(stop), reconcileBool(checkpoint), reconcileBool(stop), reconcileBool(checkpoint), cursor)
	if got != want {
		t.Fatalf("грант на %d: used|quarantined|closed|точный stop|точный checkpoint|есть stop|есть checkpoint|cursor = %s, ожидается %s", g.Amount, got, want)
	}
}

func reconcileBool(b bool) byte {
	if b {
		return 't'
	}
	return 'f'
}

func (f reconcileFixture) pendingRow(t *testing.T, key int) string {
	t.Helper()
	got := f.pg.must(t, f.db, fmt.Sprintf(`SELECT id IS NULL AND amount IS NULL AND used = 0
    AND NOT quarantined AND closed IS NOT TRUE AND stop_ref IS NULL AND checkpoint_ref IS NULL
    AND (final_cursor IS NULL OR final_cursor = 0), to_jsonb(g)
FROM fleet_accounting.byte_grant g WHERE subscription_id = '%s' AND idempotency_key = '%s';`, f.sub, escrowID(key)))
	if !strings.HasPrefix(got, "t|") {
		t.Fatal("нет исходной строки pending без состояния сверки")
	}
	return got
}

func (f reconcileFixture) stream(t *testing.T, iss accounting.Issuer, ack int, events ...accounting.Event) {
	t.Helper()
	got := f.pg.must(t, f.db, fmt.Sprintf(`SELECT COALESCE(max(c.ack_seq), -1), count(e.seq),
    COALESCE(string_agg(concat_ws('/', e.seq, e.subscription_id, encode(e.local_id, 'hex'), e.epoch,
        COALESCE(e.grant_id::text, ''), e.up_bytes, e.down_bytes, e.observed_at_ns), ',' ORDER BY e.seq) FILTER (WHERE e.seq IS NOT NULL), '')
FROM fleet_accounting.usage_cursor c LEFT JOIN fleet_accounting.usage_event e USING (chain_id, agent_incarnation)
WHERE c.chain_id = '%s' AND c.agent_incarnation = '%s';`, iss.Chain, iss.Incarnation))
	rows := make([]string, 0, len(events))
	for _, e := range events {
		rows = append(rows, fmt.Sprintf("%d/%s/%x/%d/%s/%d/%d/%d", e.Seq, e.Subscription, e.LocalCredential, e.Epoch, e.GrantID, e.Up, e.Down, e.ObservedAt.UnixNano()))
	}
	want := fmt.Sprintf("%d|%d|%s", ack, len(events), strings.Join(rows, ","))
	if got != want {
		t.Fatalf("ACK и журнал потока = %s, ожидается %s", got, want)
	}
}

func (f reconcileFixture) snapshot(t *testing.T) string {
	t.Helper()
	return f.pg.must(t, f.db, `SELECT jsonb_build_array(
    (SELECT jsonb_agg(to_jsonb(l) ORDER BY l.subscription_id) FROM fleet_accounting.ledger l),
    (SELECT jsonb_agg(to_jsonb(g) ORDER BY g.chain_id, g.node_id, g.assignment_id, g.assignment_generation, g.agent_incarnation, g.idempotency_key) FROM fleet_accounting.byte_grant g),
    (SELECT jsonb_agg(to_jsonb(c) ORDER BY c.chain_id, c.agent_incarnation) FROM fleet_accounting.usage_cursor c),
    (SELECT jsonb_agg(to_jsonb(e) ORDER BY e.chain_id, e.agent_incarnation, e.seq) FROM fleet_accounting.usage_event e));`)
}

func (f reconcileFixture) unchanged(t *testing.T, want string) {
	t.Helper()
	if f.snapshot(t) != want {
		t.Fatal("отказ или повтор изменил ledger, grants, cursors либо журнал")
	}
}

// Теряем результат только после ответа реального psql, не меняя запрос,
// аргументы, серверный код или обработку ошибки в pgstore.
func (f reconcileFixture) loseReply(t *testing.T, call func(*pgstore.Store) error) {
	t.Helper()
	c := &reconcileLossConnector{usageFixtureConnector: usageFixtureConnector{fixtureConnector{f.pg, f.db}}}
	pool := sql.OpenDB(c)
	t.Cleanup(func() { _ = pool.Close() })
	reconcileWant(t, "потерянный ответ", call(pgstore.New(pool)), accounting.ErrUnavailable)
	reconcileClose(t, pool)
	if c.responses.Load() != 1 {
		t.Fatal("ответ PostgreSQL не был потерян ровно один раз")
	}
}

type reconcileLossConnector struct {
	usageFixtureConnector
	responses atomic.Int32
}

func (c *reconcileLossConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.usageFixtureConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return reconcileLossConn{usageFixtureConn: conn.(usageFixtureConn), responses: &c.responses}, nil
}

type reconcileLossConn struct {
	usageFixtureConn
	responses *atomic.Int32
}

func (c reconcileLossConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.usageFixtureConn.QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	_ = rows.Close()
	c.responses.Add(1)
	// Не ErrBadConn: database/sql не должен скрыто повторять мутацию.
	return nil, errors.New("fixture-only lost PostgreSQL reply")
}

func (f reconcileFixture) raceInputs(t *testing.T) (accounting.Event, accounting.Event) {
	t.Helper()
	e1, e2 := reconcileEvent(f.a, 1, 10), reconcileEvent(f.a, 2, 2)
	f.apply(t, f.store, 1, nil, e1)
	f.stream(t, f.issuer, 1, e1)
	return e1, e2
}

func (f reconcileFixture) checkHistory(t *testing.T, checkpointFirst bool, e1, e2 accounting.Event) {
	t.Helper()
	if checkpointFirst {
		f.balance(t, "100|14|60|26|0")
		f.grant(t, f.a, 14, true, false, false, true, "1")
		f.stream(t, f.issuer, 1, e1)
	} else {
		f.balance(t, "100|12|88|0|0")
		f.grant(t, f.a, 12, false, false, false, false, "")
		f.stream(t, f.issuer, 2, e1, e2)
	}
	f.grant(t, f.b, 0, false, false, false, false, "")
}

func (f reconcileFixture) holdRow(t *testing.T, stmt string) func() {
	t.Helper()
	release := f.pg.holdTransaction(t, f.db, stmt+` /* reconcile_fixture_row_gate */;`)
	awaitPostgres(t, 3*time.Second, func() bool {
		return f.pg.must(t, f.db, `SELECT count(*) FROM pg_stat_activity
WHERE datname = current_database() AND state = 'idle in transaction' AND query LIKE '%/* reconcile_fixture_row_gate */%';`) == "1"
	}, "удержание блокировки строки отдельной сессией")
	return release
}

func (f reconcileFixture) holdCursor(t *testing.T) func() {
	t.Helper()
	return f.holdRow(t, fmt.Sprintf(`SELECT ack_seq FROM fleet_accounting.usage_cursor
WHERE chain_id = '%s' AND agent_incarnation = '%s' FOR UPDATE`, f.issuer.Chain, f.issuer.Incarnation))
}

func (f reconcileFixture) compete(t *testing.T, usage, owner int, call func(context.Context, int)) {
	t.Helper()
	release := f.holdCursor(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	defer func() {
		release()
		wg.Wait()
	}()
	for i := range 2 {
		wg.Go(func() { call(ctx, i) })
	}
	const waiters = `WITH RECURSIVE activity AS MATERIALIZED (
    SELECT pid, query, wait_event_type, state FROM pg_stat_activity
    WHERE datname = current_database() AND pid <> pg_backend_pid()
), gate AS (
    SELECT pid FROM activity WHERE state = 'idle in transaction' AND query LIKE '%/* reconcile_fixture_row_gate */%'
), blocked(pid) AS (
    SELECT pid FROM gate
    UNION
    SELECT a.pid FROM activity a JOIN blocked b ON b.pid = ANY(pg_blocking_pids(a.pid))
    WHERE a.wait_event_type = 'Lock'
), callers AS (
    SELECT a.pid, a.query FROM activity a JOIN blocked b USING (pid) WHERE a.pid NOT IN (SELECT pid FROM gate)
)
SELECT count(*) FILTER (WHERE query LIKE '%fleet_accounting.apply_usage%'),
       count(*) FILTER (WHERE query LIKE '%fleet_accounting.reconcile_grant%'), count(*)
FROM callers;`
	want := fmt.Sprintf("%d|%d|2", usage, owner)
	awaitPostgres(t, 5*time.Second, func() bool {
		return f.pg.must(t, f.db, waiters) == want
	}, "две реальные сессии в цепочке блокировки исходной строки курсора")
	// Ошибка NOWAIT означает, что писатель уже взял строку ledger перед
	// курсором. Табличные блокировки, взятые планировщиком, не показатель.
	if got := f.pg.must(t, f.db, fmt.Sprintf(`SELECT subscription_id FROM fleet_accounting.ledger
WHERE subscription_id = '%s' AND epoch = %d FOR UPDATE NOWAIT;`, f.sub, reconcileEpoch)); got != f.sub {
		t.Fatal("нет контрольной строки ledger для проверки порядка блокировок")
	}
}
