package history

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func TestEchoGuardAndRing(t *testing.T) {
	eg := &EchoGuard{}
	h := ComputeHash("text", []byte("hello redmi"))
	if eg.ShouldSuppress(h) {
		t.Fatal("should not suppress before marking")
	}
	eg.MarkApplied(h)
	if !eg.ShouldSuppress(h) {
		t.Fatal("expected echo suppression right after MarkApplied")
	}

	ring := NewRing(3)
	for i := 0; i < 5; i++ {
		ring.Add(Item{ID: string(rune('a' + i)), Type: "text", Hash: ComputeHash("text", []byte{byte(i)}), Text: "msg"})
	}
	list := ring.List()
	if len(list) != 3 {
		t.Fatalf("expected ring cap 3, got %d", len(list))
	}
	if list[0].ID != "e" {
		t.Fatalf("expected newest first 'e', got %q", list[0].ID)
	}
}

func TestValidatePNG(t *testing.T) {
	// Invalid magic bytes must fail
	if _, _, err := ValidatePNG([]byte("not a png at all")); err == nil {
		t.Fatal("expected invalid PNG to fail")
	}
	// Valid 2x2 PNG must pass
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	w, h, err := ValidatePNG(buf.Bytes())
	if err != nil || w != 2 || h != 2 {
		t.Fatalf("expected 2x2 valid PNG, got w=%d h=%d err=%v", w, h, err)
	}
}

func TestPersistentHotCacheAndDiskSearch(t *testing.T) {
	dir := t.TempDir()
	store, err := NewPersistentStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	total := HotCacheItems + 25
	for i := 0; i < total; i++ {
		id := string(rune('a'+(i%26))) + string(rune('0'+(i/26)))
		txt := "entry-" + id
		if i == 0 {
			txt = "oldest-unique-needle"
		}
		store.Add(Item{
			ID:        id,
			Type:      "text",
			Hash:      ComputeHash("text", []byte(txt)),
			Origin:    "PC",
			Text:      txt,
			Timestamp: int64(1000 + i),
		})
	}
	if got := store.Count(); got != total {
		t.Fatalf("expected total count %d, got %d", total, got)
	}
	if got := len(store.List()); got != HotCacheItems {
		t.Fatalf("expected hot cache capped at %d, got %d", HotCacheItems, got)
	}
	// 最早一条已被挤出内存热缓存，但磁盘全文搜索与按 ID 查询仍应精确命中。
	matches, n := store.Search("oldest-unique-needle", "text", 0, 10)
	if n != 1 || len(matches) != 1 || matches[0].Text != "oldest-unique-needle" {
		t.Fatalf("expected disk search hit, got n=%d matches=%+v", n, matches)
	}
	gotItem, ok := store.Get(matches[0].ID)
	if !ok || gotItem.Text != "oldest-unique-needle" {
		t.Fatalf("expected disk Get hit, got ok=%v item=%+v", ok, gotItem)
	}

	// 重启后重新加载，也应保持内存封顶且总数正确。
	reloaded, err := NewPersistentStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Count() != total || len(reloaded.List()) != HotCacheItems {
		t.Fatalf("reloaded mismatch: count=%d cache=%d", reloaded.Count(), len(reloaded.List()))
	}
}
