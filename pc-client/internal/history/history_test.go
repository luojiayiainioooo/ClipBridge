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
