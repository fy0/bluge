package index

import "testing"

func TestPostingsRewindDoesNotRecycleLiveIterator(t *testing.T) {
	cfg := InMemoryOnlyConfig().WithNormCalc(func(string, int) float32 { return 1 })
	idx, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	b := NewBatch()
	for _, id := range []string{"a", "b"} {
		b.Update(testIdentifier(id), &FakeDocument{
			NewFakeField("_id", id, true, false, false),
			NewFakeField("name", "test", false, false, true),
		})
	}
	if err := idx.Batch(b); err != nil {
		t.Fatal(err)
	}
	r, err := idx.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	it, err := r.PostingsIterator([]byte("test"), "name", false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	for _, n := range []uint64{1, 0} {
		hit, err := it.Advance(n)
		if err != nil || hit == nil || hit.Number() != n {
			t.Fatalf("advance %d: got %v, err %v", n, hit, err)
		}
	}
	other, err := r.PostingsIterator([]byte("missing"), "name", false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if it == other {
		t.Fatal("rewound iterator reused while still in use")
	}
	defer other.Close()
	hit, err := it.Next()
	if err != nil || hit == nil || hit.Number() != 1 {
		t.Fatalf("lost next document after rewind: got %v, err %v", hit, err)
	}
}
