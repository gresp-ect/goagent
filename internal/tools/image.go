package tools

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"image"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"gocode/internal/llm"
)

const (
	maxImageFileBytes    int64 = 20 << 20 // 20 MiB raw file cap
	maxImageLongEdge           = 1568     // optimal vision long-edge bound
	maxEncodedImageBytes       = 1500 * 1024
)

// detectImageMIME inspects the file header (first 512 bytes) and returns a
// supported raster image MIME type, or "" for non-image files.
func detectImageMIME(fullPath string) string {
	f, err := os.Open(fullPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	var head [512]byte
	n, _ := f.Read(head[:])
	if n == 0 {
		return ""
	}
	chunk := head[:n]
	if isWebPHeader(chunk) {
		return "image/webp"
	}
	mime := http.DetectContentType(chunk)
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return mime
	default:
		return ""
	}
}

func isWebPHeader(b []byte) bool {
	return len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP"
}

func loadImageRichResult(relPath, fullPath string, fileSize int64, mimeType string) (RichResult, error) {
	if fileSize > maxImageFileBytes {
		return RichResult{}, fmt.Errorf("image %s is too large (%s, max %s)", relPath, formatBytesCompact(fileSize), formatBytesCompact(maxImageFileBytes))
	}
	raw, err := os.ReadFile(fullPath)
	if err != nil {
		return RichResult{}, err
	}

	slashPath := filepath.ToSlash(relPath)
	if mimeType == "image/webp" {
		w, h, ok := webpDimensions(raw)
		if len(raw) > maxEncodedImageBytes {
			return RichResult{}, fmt.Errorf("webp image %s exceeds %s after read (%s); resize or convert to PNG/JPEG first",
				relPath, formatBytesCompact(maxEncodedImageBytes), formatBytesCompact(int64(len(raw))))
		}
		dimText := "unknown dimensions"
		if ok {
			dimText = fmt.Sprintf("%dx%d", w, h)
		}
		return RichResult{
			Output: fmt.Sprintf("Image file: %s\nFormat: WEBP | Dimensions: %s | Size: %s",
				slashPath, dimText, formatBytesCompact(int64(len(raw)))),
			Images: []llm.ImagePart{{
				MediaType: "image/webp",
				Data:      base64.StdEncoding.EncodeToString(raw),
				Path:      slashPath,
			}},
		}, nil
	}

	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return RichResult{}, fmt.Errorf("decode image metadata for %s: %w", relPath, err)
	}
	origW, origH := cfg.Width, cfg.Height
	origLabel := strings.ToUpper(format)
	if origLabel == "" {
		origLabel = strings.ToUpper(strings.TrimPrefix(mimeType, "image/"))
	}

	// Fast path: already within dimension and payload limits.
	if max(origW, origH) <= maxImageLongEdge && len(raw) <= maxEncodedImageBytes {
		return RichResult{
			Output: fmt.Sprintf("Image file: %s\nFormat: %s | Dimensions: %dx%d | Size: %s",
				slashPath, origLabel, origW, origH, formatBytesCompact(int64(len(raw)))),
			Images: []llm.ImagePart{{
				MediaType: mimeType,
				Data:      base64.StdEncoding.EncodeToString(raw),
				Path:      slashPath,
			}},
		}, nil
	}

	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return RichResult{}, fmt.Errorf("decode image %s: %w", relPath, err)
	}
	outW, outH := fitDimensions(origW, origH, maxImageLongEdge)
	scaled := img
	if outW != origW || outH != origH {
		scaled = resizeImageBilinear(img, outW, outH)
	}

	outBytes, outMIME, err := encodeBoundedImage(scaled, mimeType)
	if err != nil {
		return RichResult{}, fmt.Errorf("encode resized image %s: %w", relPath, err)
	}
	outLabel := strings.ToUpper(strings.TrimPrefix(outMIME, "image/"))
	return RichResult{
		Output: fmt.Sprintf("Image file: %s\nFormat: %s -> %s | Original: %dx%d (%s) | Attached: %dx%d (%s)",
			slashPath, origLabel, outLabel, origW, origH, formatBytesCompact(int64(len(raw))),
			outW, outH, formatBytesCompact(int64(len(outBytes)))),
		Images: []llm.ImagePart{{
			MediaType: outMIME,
			Data:      base64.StdEncoding.EncodeToString(outBytes),
			Path:      slashPath,
		}},
	}, nil
}

func fitDimensions(w, h, maxEdge int) (int, int) {
	if w <= 0 || h <= 0 || max(w, h) <= maxEdge {
		return max(1, w), max(1, h)
	}
	if w >= h {
		nh := max(1, (h*maxEdge+w/2)/w)
		return maxEdge, nh
	}
	nw := max(1, (w*maxEdge+h/2)/h)
	return nw, maxEdge
}

func resizeImageBilinear(src image.Image, dstW, dstH int) *image.NRGBA {
	sb := src.Bounds()
	srcW, srcH := sb.Dx(), sb.Dy()
	nrgba := image.NewNRGBA(image.Rect(0, 0, srcW, srcH))
	draw.Draw(nrgba, nrgba.Bounds(), src, sb.Min, draw.Src)

	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	if srcW <= 0 || srcH <= 0 {
		return dst
	}
	xRatio := float64(srcW) / float64(dstW)
	yRatio := float64(srcH) / float64(dstH)

	for y := 0; y < dstH; y++ {
		sy := (float64(y)+0.5)*yRatio - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(sy)
		y1 := min(y0+1, srcH-1)
		fy := sy - float64(y0)
		if y0 >= srcH {
			y0, y1, fy = srcH-1, srcH-1, 0
		}
		for x := 0; x < dstW; x++ {
			sx := (float64(x)+0.5)*xRatio - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(sx)
			x1 := min(x0+1, srcW-1)
			fx := sx - float64(x0)
			if x0 >= srcW {
				x0, x1, fx = srcW-1, srcW-1, 0
			}

			i00 := nrgba.PixOffset(x0, y0)
			i10 := nrgba.PixOffset(x1, y0)
			i01 := nrgba.PixOffset(x0, y1)
			i11 := nrgba.PixOffset(x1, y1)
			di := dst.PixOffset(x, y)

			w00 := (1 - fx) * (1 - fy)
			w10 := fx * (1 - fy)
			w01 := (1 - fx) * fy
			w11 := fx * fy

			for c := 0; c < 4; c++ {
				v := float64(nrgba.Pix[i00+c])*w00 +
					float64(nrgba.Pix[i10+c])*w10 +
					float64(nrgba.Pix[i01+c])*w01 +
					float64(nrgba.Pix[i11+c])*w11
				if v < 0 {
					v = 0
				} else if v > 255 {
					v = 255
				}
				dst.Pix[di+c] = uint8(v + 0.5)
			}
		}
	}
	return dst
}

func encodeBoundedImage(img image.Image, origMIME string) ([]byte, string, error) {
	hasAlpha := imageHasAlpha(img)
	var buf bytes.Buffer

	// Keep PNG/GIF fidelity when compact enough or when transparency must be preserved.
	if origMIME == "image/gif" {
		if err := gif.Encode(&buf, img, nil); err == nil && buf.Len() <= maxEncodedImageBytes {
			return buf.Bytes(), "image/gif", nil
		}
		buf.Reset()
	}
	if origMIME == "image/png" || hasAlpha {
		enc := png.Encoder{CompressionLevel: png.BestCompression}
		if err := enc.Encode(&buf, img); err == nil && (buf.Len() <= maxEncodedImageBytes || hasAlpha) {
			return buf.Bytes(), "image/png", nil
		}
		buf.Reset()
	}

	for _, q := range []int{85, 70, 55} {
		buf.Reset()
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: q}); err != nil {
			return nil, "", err
		}
		if buf.Len() <= maxEncodedImageBytes || q == 55 {
			return buf.Bytes(), "image/jpeg", nil
		}
	}
	return buf.Bytes(), "image/jpeg", nil
}

func imageHasAlpha(img image.Image) bool {
	if nrgba, ok := img.(*image.NRGBA); ok {
		for i := 3; i < len(nrgba.Pix); i += 4 {
			if nrgba.Pix[i] != 0xff {
				return true
			}
		}
		return false
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			_, _, _, a := img.At(x, y).RGBA()
			if a != 0xffff {
				return true
			}
		}
	}
	return false
}

func webpDimensions(b []byte) (int, int, bool) {
	if !isWebPHeader(b) || len(b) < 30 {
		return 0, 0, false
	}
	chunk := string(b[12:16])
	switch chunk {
	case "VP8X":
		w := 1 + int(b[24]) | int(b[25])<<8 | int(b[26])<<16
		h := 1 + int(b[27]) | int(b[28])<<8 | int(b[29])<<16
		return w, h, true
	case "VP8L":
		if b[20] != 0x2f {
			return 0, 0, false
		}
		bits := binary.LittleEndian.Uint32(b[21:25])
		w := int(bits&0x3FFF) + 1
		h := int((bits>>14)&0x3FFF) + 1
		return w, h, true
	case "VP8 ":
		if b[23] != 0x9d || b[24] != 0x01 || b[25] != 0x2a {
			return 0, 0, false
		}
		w := int(binary.LittleEndian.Uint16(b[26:28])) & 0x3FFF
		h := int(binary.LittleEndian.Uint16(b[28:30])) & 0x3FFF
		return w, h, true
	default:
		return 0, 0, false
	}
}

func formatBytesCompact(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}
