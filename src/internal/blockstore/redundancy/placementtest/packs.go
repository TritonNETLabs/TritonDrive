package placementtest

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
)

// Packs of small blocks (ADR-0022): pieces, their packs' live counts,
// retirement, moves and listings.

// SamplePack is a pack of n pieces of 100 bytes each, derived from seed.
func SamplePack(seed byte, n int) (redundancy.Placement, []redundancy.Piece) {
	p := sample(blockstore.Sum([]byte{'p', 'a', 'c', 'k', seed}), seed, 3)
	p.Size, p.Pack = int64(n)*100, true
	var pieces []redundancy.Piece
	for i := range n {
		pieces = append(pieces, redundancy.Piece{ID: blockstore.Sum([]byte{'p', seed, byte(i)}), Pack: p.ID, Offset: int64(i) * 100, Size: 100})
	}
	return p, pieces
}

// usage returns a pack's live pieces and bytes, as SparsePacks reports
// them; ok is false for a retired pack or one at least that full.
func usage(t *testing.T, s redundancy.PlacementStore, pack blockstore.BlockID) (redundancy.PackUsage, bool) {
	t.Helper()
	all, err := s.SparsePacks(ctx, 1.01, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range all {
		if u.ID == pack {
			return u, true
		}
	}
	return redundancy.PackUsage{}, false
}

func retired(t *testing.T, s redundancy.PlacementStore, cutoff time.Time) map[blockstore.BlockID]bool {
	t.Helper()
	ids, err := s.Retired(ctx, cutoff, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[blockstore.BlockID]bool{}
	for _, id := range ids {
		out[id] = true
	}
	return out
}

func runPacks(t *testing.T, open func(t *testing.T) redundancy.PlacementStore) {
	t.Run("PutPackAndLocate", func(t *testing.T) {
		s := open(t)
		plain := Sample(70, 3)
		s.Put(ctx, plain)
		pack, pieces := SamplePack(71, 4)
		if err := s.PutPack(ctx, pack, pieces); err != nil {
			t.Fatal(err)
		}
		for _, pc := range pieces {
			got, at, err := s.Locate(ctx, pc.ID)
			if err != nil || at == nil || *at != pc || !Equal(got, pack) {
				t.Fatalf("Locate(%s) = %+v, %+v, %v", pc.ID, got, at, err)
			}
		}
		if got, at, err := s.Locate(ctx, plain.ID); err != nil || at != nil || !Equal(got, plain) {
			t.Fatalf("Locate(plain) = %+v, %+v, %v", got, at, err)
		}
		if _, _, err := s.Locate(ctx, blockstore.Sum([]byte("nothing"))); !errors.Is(err, blockstore.ErrNotFound) {
			t.Fatalf("Locate(missing): %v", err)
		}
		if got, err := s.Get(ctx, pack.ID); err != nil || !got.Pack {
			t.Fatalf("a pack's own placement = %+v, %v", got, err)
		}
		if got, _ := s.Pieces(ctx, pack.ID); len(got) != 4 || got[0] != pieces[0] || got[3] != pieces[3] {
			t.Fatalf("Pieces = %+v", got)
		}
		// Listings: the layers above see the plain block and the pieces;
		// scrubs and repairs see the plain block and the pack.
		vis, _ := s.ListVisible(ctx, blockstore.BlockID{}, 0)
		want := map[blockstore.BlockID]bool{plain.ID: true}
		for _, pc := range pieces {
			want[pc.ID] = true
		}
		if len(vis) != len(want) {
			t.Fatalf("ListVisible = %d ids, want %d", len(vis), len(want))
		}
		for i, id := range vis {
			if !want[id] || (i > 0 && string(vis[i-1][:]) >= string(id[:])) {
				t.Fatalf("ListVisible: %s unexpected or out of order", id)
			}
		}
		if page, _ := s.ListVisible(ctx, vis[1], 2); len(page) != 2 || page[0] != vis[2] {
			t.Fatalf("ListVisible pages: %v", page)
		}
		all, _ := s.List(ctx, blockstore.BlockID{}, 0)
		if len(all) != 2 {
			t.Fatalf("List = %v; want the plain block and the pack", all)
		}
		sum, _ := s.Summary(ctx)
		if sum.Packs != 1 || sum.PackBytes != 400 || sum.Pieces != 4 || sum.PieceBytes != 400 || sum.Blocks != 2 || sum.RetiredPacks != 0 {
			t.Fatalf("summary = %+v", sum)
		}
		if u, ok := usage(t, s, pack.ID); !ok || u.LivePieces != 4 || u.LiveBytes != 400 || u.Size != 400 || u.Profile != pack.Profile {
			t.Fatalf("usage = %+v, %v", u, ok)
		}
		// Again: pieces already recorded keep their place.
		if err := s.PutPack(ctx, pack, pieces); err != nil {
			t.Fatal(err)
		}
		if u, _ := usage(t, s, pack.ID); u.LivePieces != 4 {
			t.Fatalf("a repeated PutPack counted pieces twice: %+v", u)
		}
	})

	t.Run("PutPackRejectsBadPieces", func(t *testing.T) {
		s := open(t)
		pack, pieces := SamplePack(72, 2)
		for name, bad := range map[string]func(*redundancy.Piece){
			"past the end": func(p *redundancy.Piece) { p.Offset = 350 },
			"negative":     func(p *redundancy.Piece) { p.Offset = -1 },
			"empty":        func(p *redundancy.Piece) { p.Size = 0 },
			"another pack": func(p *redundancy.Piece) { p.Pack = blockstore.Sum([]byte("x")) },
			"zero id":      func(p *redundancy.Piece) { p.ID = blockstore.BlockID{} },
		} {
			ps := append([]redundancy.Piece(nil), pieces...)
			bad(&ps[1])
			if err := s.PutPack(ctx, pack, ps); err == nil {
				t.Errorf("%s: accepted", name)
			}
		}
		if _, _, err := s.Locate(ctx, pieces[0].ID); !errors.Is(err, blockstore.ErrNotFound) {
			t.Fatalf("a refused pack left a piece: %v", err)
		}
	})

	t.Run("DeletePieceRetiresEmptyPacks", func(t *testing.T) {
		s := open(t)
		pack, pieces := SamplePack(73, 3)
		s.PutPack(ctx, pack, pieces)
		t0 := time.Unix(1800000000, 0)
		for i, pc := range pieces[:2] {
			if err := s.DeletePiece(ctx, pc.ID, t0); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.Locate(ctx, pc.ID); !errors.Is(err, blockstore.ErrNotFound) {
				t.Fatalf("deleted piece found: %v", err)
			}
			if u, ok := usage(t, s, pack.ID); !ok || u.LivePieces != int64(2-i) || u.LiveBytes != int64(200-100*i) {
				t.Fatalf("after deleting %d: %+v, %v", i+1, u, ok)
			}
		}
		if len(retired(t, s, t0.Add(time.Hour))) != 0 {
			t.Fatal("a pack with a piece left was retired")
		}
		if err := s.DeletePiece(ctx, pieces[0].ID, t0); err != nil {
			t.Fatalf("deleting a deleted piece: %v", err)
		}
		if err := s.DeletePiece(ctx, pieces[2].ID, t0); err != nil {
			t.Fatal(err)
		}
		if r := retired(t, s, t0.Add(time.Second)); !r[pack.ID] {
			t.Fatalf("the emptied pack was not retired: %v", r)
		}
		if r := retired(t, s, t0); len(r) != 0 {
			t.Fatal("Retired ignores the cutoff")
		}
		if _, ok := usage(t, s, pack.ID); ok {
			t.Fatal("a retired pack is listed as sparse")
		}
		// Retired, the pack is still there to read until it is deleted.
		if _, err := s.Get(ctx, pack.ID); err != nil {
			t.Fatalf("retired pack gone: %v", err)
		}
		if sum, _ := s.Summary(ctx); sum.RetiredPacks != 1 || sum.Pieces != 0 {
			t.Fatalf("summary = %+v", sum)
		}
		s.Delete(ctx, pack.ID)
		if r := retired(t, s, t0.Add(time.Hour)); len(r) != 0 {
			t.Fatal("a deleted pack is still listed as retired")
		}
	})

	t.Run("MovePieces", func(t *testing.T) {
		s := open(t)
		a, ap := SamplePack(74, 4)
		b, bp := SamplePack(75, 2)
		s.PutPack(ctx, a, ap)
		s.PutPack(ctx, b, bp)
		now := time.Unix(1800000000, 0)
		s.DeletePiece(ctx, ap[0].ID, now)
		s.DeletePiece(ctx, ap[1].ID, now)
		// Sparse: a is half full; b is full.
		if sparse, _ := s.SparsePacks(ctx, 0.6, 0); len(sparse) != 1 || sparse[0].ID != a.ID {
			t.Fatalf("SparsePacks(0.6) = %+v", sparse)
		}
		if sparse, _ := s.SparsePacks(ctx, 0.5, 0); len(sparse) != 0 {
			t.Fatalf("SparsePacks(0.5) = %+v; half full is not below half", sparse)
		}
		// Move a's live pieces and one of b's into c; one of the moves names
		// a piece already deleted, and one names the wrong pack.
		c, _ := SamplePack(76, 3)
		moves := []redundancy.Move{
			{Piece: redundancy.Piece{ID: ap[2].ID, Pack: c.ID, Offset: 0, Size: 100}, From: a.ID},
			{Piece: redundancy.Piece{ID: ap[3].ID, Pack: c.ID, Offset: 100, Size: 100}, From: a.ID},
			{Piece: redundancy.Piece{ID: ap[0].ID, Pack: c.ID, Offset: 200, Size: 100}, From: a.ID}, // deleted
			{Piece: redundancy.Piece{ID: bp[0].ID, Pack: c.ID, Offset: 200, Size: 100}, From: a.ID}, // not in a
		}
		n, err := s.MovePieces(ctx, c, moves, now)
		if err != nil || n != 2 {
			t.Fatalf("MovePieces = %d, %v; want 2", n, err)
		}
		if _, at, _ := s.Locate(ctx, ap[3].ID); at == nil || at.Pack != c.ID || at.Offset != 100 {
			t.Fatalf("moved piece at %+v", at)
		}
		if _, at, _ := s.Locate(ctx, bp[0].ID); at == nil || at.Pack != b.ID {
			t.Fatalf("a piece named with the wrong pack moved: %+v", at)
		}
		if _, _, err := s.Locate(ctx, ap[0].ID); !errors.Is(err, blockstore.ErrNotFound) {
			t.Fatal("a deleted piece came back")
		}
		if r := retired(t, s, now.Add(time.Second)); !r[a.ID] || r[b.ID] || r[c.ID] {
			t.Fatalf("retired = %v; want only the emptied pack", r)
		}
		if u, ok := usage(t, s, c.ID); !ok || u.LivePieces != 2 || u.LiveBytes != 200 {
			t.Fatalf("new pack usage = %+v, %v", u, ok)
		}
		if got, _ := s.Pieces(ctx, c.ID); len(got) != 2 {
			t.Fatalf("Pieces(new) = %+v", got)
		}
		// A move in which nothing moves leaves its new pack retired.
		d, _ := SamplePack(77, 1)
		if n, err := s.MovePieces(ctx, d, []redundancy.Move{{Piece: redundancy.Piece{ID: ap[0].ID, Pack: d.ID, Size: 100}, From: a.ID}}, now); err != nil || n != 0 {
			t.Fatalf("empty move = %d, %v", n, err)
		}
		if r := retired(t, s, now.Add(time.Second)); !r[d.ID] {
			t.Fatal("an unused new pack was not retired")
		}
		if _, err := s.MovePieces(ctx, d, []redundancy.Move{{Piece: redundancy.Piece{ID: bp[1].ID, Pack: d.ID, Offset: 50, Size: 100}, From: b.ID}}, now); err == nil {
			t.Fatal("moved a piece past the end of its new pack")
		}
	})

	// Writers deleting pieces while a compactor moves them: every piece
	// ends in exactly one pack, and each pack's live counts are its pieces.
	t.Run("ConcurrentDeletesAndMoves", func(t *testing.T) {
		s := open(t)
		const packs, per = 6, 10
		var all []redundancy.Piece
		var srcs []redundancy.Placement
		for i := range packs {
			p, ps := SamplePack(byte(100+i), per)
			if err := s.PutPack(ctx, p, ps); err != nil {
				t.Fatal(err)
			}
			srcs = append(srcs, p)
			all = append(all, ps...)
		}
		now := time.Unix(1800000000, 0)
		var wg sync.WaitGroup
		for w := range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := w; i < len(all); i += 3 {
					if i%2 == 0 {
						if err := s.DeletePiece(ctx, all[i].ID, now); err != nil {
							t.Errorf("DeletePiece: %v", err)
						}
					}
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i, src := range srcs {
				dst, _ := SamplePack(byte(200+i), per)
				var moves []redundancy.Move
				for j, pc := range all[i*per : (i+1)*per] {
					moves = append(moves, redundancy.Move{Piece: redundancy.Piece{ID: pc.ID, Pack: dst.ID, Offset: int64(j) * 100, Size: 100}, From: src.ID})
				}
				if _, err := s.MovePieces(ctx, dst, moves, now); err != nil {
					t.Errorf("MovePieces: %v", err)
				}
			}
		}()
		wg.Wait()
		live := 0
		seen := map[blockstore.BlockID]bool{}
		for _, u := range mustSparse(t, s) {
			pcs, err := s.Pieces(ctx, u.ID)
			if err != nil {
				t.Fatal(err)
			}
			var bytes int64
			for _, pc := range pcs {
				if seen[pc.ID] {
					t.Fatalf("piece %s in two packs", pc.ID)
				}
				seen[pc.ID] = true
				bytes += pc.Size
			}
			if int64(len(pcs)) != u.LivePieces || bytes != u.LiveBytes {
				t.Fatalf("pack %s counts %d pieces, %d bytes; holds %d, %d", u.ID, u.LivePieces, u.LiveBytes, len(pcs), bytes)
			}
			live += len(pcs)
		}
		if live != len(all)/2 {
			t.Fatalf("%d pieces live, want %d", live, len(all)/2)
		}
		if sum, _ := s.Summary(ctx); sum.Pieces != int64(live) {
			t.Fatalf("summary counts %d pieces, %d live", sum.Pieces, live)
		}
	})
}

// mustSparse lists every pack with live pieces.
func mustSparse(t *testing.T, s redundancy.PlacementStore) []redundancy.PackUsage {
	t.Helper()
	all, err := s.SparsePacks(ctx, 1.01, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []redundancy.PackUsage
	for _, u := range all {
		if u.LivePieces > 0 {
			out = append(out, u)
		}
	}
	if len(out) == 0 {
		t.Fatal(fmt.Errorf("no packs with pieces"))
	}
	return out
}
