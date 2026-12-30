package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocode/internal/security"
)

func TestReadFileLightweightImageSupport(t *testing.T) {
	dir := t.TempDir()
	pol, err := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := NewRegistry(Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Small PNG fast-path (no resize, exact bytes preserved).
	small := image.NewNRGBA(image.Rect(0, 0, 120, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 120; x++ {
			small.SetNRGBA(x, y, color.NRGBA{R: 30, G: 140, B: 220, A: 255})
		}
	}
	var smallBuf bytes.Buffer
	if err := png.Encode(&smallBuf, small); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "small.png"), smallBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	out, imgs, isErr := reg.ExecuteRich(context.Background(), "read_file", json.RawMessage(`{"path":"small.png"}`))
	if isErr {
		t.Fatalf("read_file small.png failed: %s", out)
	}
	if !strings.Contains(out, "Format: PNG") || !strings.Contains(out, "120x80") {
		t.Fatalf("unexpected image metadata output: %s", out)
	}
	if len(imgs) != 1 || imgs[0].MediaType != "image/png" || imgs[0].Data == "" {
		t.Fatalf("expected 1 PNG attachment, got %+v", imgs)
	}

	// 2. Oversized JPEG (> maxImageLongEdge) is auto-resized proportionally.
	big := image.NewRGBA(image.Rect(0, 0, 2400, 1200))
	for y := 0; y < 1200; y += 4 {
		for x := 0; x < 2400; x += 4 {
			big.SetRGBA(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 90, A: 255})
		}
	}
	var bigBuf bytes.Buffer
	if err := jpeg.Encode(&bigBuf, big, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	// Write without extension to confirm magic-byte detection.
	if err := os.WriteFile(filepath.Join(dir, "shot_no_ext"), bigBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	out2, imgs2, isErr := reg.ExecuteRich(context.Background(), "read_file", json.RawMessage(`{"path":"shot_no_ext"}`))
	if isErr {
		t.Fatalf("read_file shot_no_ext failed: %s", out2)
	}
	if !strings.Contains(out2, "Original: 2400x1200") || !strings.Contains(out2, "Attached: 1568x784") {
		t.Fatalf("expected resized dimensions in output:\n%s", out2)
	}
	if len(imgs2) != 1 || imgs2[0].MediaType != "image/jpeg" {
		t.Fatalf("expected 1 JPEG attachment, got %+v", imgs2)
	}
	rawOut, err := base64.StdEncoding.DecodeString(imgs2[0].Data)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(rawOut))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Width != 1568 || cfg.Height != 784 {
		t.Fatalf("decoded resized image = %dx%d, want 1568x784", cfg.Width, cfg.Height)
	}

	// 3. Non-image binary files are still rejected cleanly.
	if err := os.WriteFile(filepath.Join(dir, "blob.bin"), []byte{0x00, 0x01, 0x02, 0x03}, 0o644); err != nil {
		t.Fatal(err)
	}
	errOut, imgs3, isErr := reg.ExecuteRich(context.Background(), "read_file", json.RawMessage(`{"path":"blob.bin"}`))
	if !isErr || len(imgs3) != 0 || !strings.Contains(errOut, "cannot read binary file") {
		t.Fatalf("expected binary file rejection, got isErr=%t imgs=%d out=%q", isErr, len(imgs3), errOut)
	}
}
