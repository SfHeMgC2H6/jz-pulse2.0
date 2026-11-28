package util

import (
	"encoding/binary"
	"image"
	"image/color"
	"testing"
)

func testOrientationImage() *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, 2, 3))
	colors := []color.NRGBA{
		{R: 1, A: 255}, {R: 2, A: 255},
		{R: 3, A: 255}, {R: 4, A: 255},
		{R: 5, A: 255}, {R: 6, A: 255},
	}
	for i, c := range colors {
		img.Set(i%2, i/2, c)
	}
	return img
}

func TestApplyOrientation(t *testing.T) {
	src := testOrientationImage()
	cw := applyOrientation(src, 6).(*image.NRGBA)
	if cw.Bounds().Dx() != 3 || cw.Bounds().Dy() != 2 {
		t.Fatalf("顺时针旋转后尺寸错误: %v", cw.Bounds())
	}
	wantCW := []uint8{5, 3, 1, 6, 4, 2}
	for i, r := range wantCW {
		if got := cw.NRGBAAt(i%3, i/3).R; got != r {
			t.Fatalf("顺时针旋转第 %d 个像素 = %d, want %d", i, got, r)
		}
	}
	ccw := applyOrientation(src, 8).(*image.NRGBA)
	wantCCW := []uint8{2, 4, 6, 1, 3, 5}
	for i, r := range wantCCW {
		if got := ccw.NRGBAAt(i%3, i/3).R; got != r {
			t.Fatalf("逆时针旋转第 %d 个像素 = %d, want %d", i, got, r)
		}
	}
	flip := applyOrientation(src, 3).(*image.NRGBA)
	if got := flip.NRGBAAt(0, 0).R; got != 6 {
		t.Fatalf("180 度旋转后首像素 = %d, want 6", got)
	}
}

func TestJPEGOrientation(t *testing.T) {
	// 最小 Exif APP1：TIFF 头 + 一个 Orientation=6 的 IFD 条目。
	tiff := make([]byte, 8+2+12)
	tiff[0], tiff[1] = 'I', 'I'
	binary.LittleEndian.PutUint16(tiff[2:4], 42)
	binary.LittleEndian.PutUint32(tiff[4:8], 8)
	binary.LittleEndian.PutUint16(tiff[8:10], 1)
	binary.LittleEndian.PutUint16(tiff[10:12], 0x0112)
	binary.LittleEndian.PutUint16(tiff[12:14], 3)
	binary.LittleEndian.PutUint32(tiff[14:18], 1)
	binary.LittleEndian.PutUint16(tiff[18:20], 6)

	payload := append([]byte("Exif\x00\x00"), tiff...)
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(jpeg[4:6], uint16(len(payload)+2))
	jpeg = append(jpeg, payload...)
	jpeg = append(jpeg, 0xFF, 0xD9)

	if got := jpegOrientation(jpeg); got != 6 {
		t.Fatalf("Exif Orientation = %d, want 6", got)
	}
	if got := jpegOrientation([]byte("not a jpeg")); got != 0 {
		t.Fatalf("非 JPEG 应返回 0，实际 %d", got)
	}
}
