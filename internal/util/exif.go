package util

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/gif"
)

// decodeImageData 解码图片；GIF 取首帧（与历史行为一致）。
func decodeImageData(data []byte) (image.Image, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err == nil {
		return img, nil
	}
	if g, gerr := gif.Decode(bytes.NewReader(data)); gerr == nil {
		return g, nil
	}
	return nil, err
}

// orientImage 按 JPEG EXIF Orientation 应用旋转/翻转。
// 非 JPEG 或没有有效方向值时原样返回。
func orientImage(data []byte, img image.Image) image.Image {
	if img == nil {
		return nil
	}
	o := jpegOrientation(data)
	if o < 2 || o > 8 {
		return img
	}
	return applyOrientation(img, o)
}

// jpegOrientation 从 JPEG 的 APP1 Exif 段读取 Orientation 标签。
// 解析是只读、带边界检查的，任何异常都回退为 0（不旋转）。
func jpegOrientation(data []byte) int {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 0
	}
	i := 2
	for i+2 <= len(data) {
		if data[i] != 0xFF {
			i++
			continue
		}
		for i < len(data) && data[i] == 0xFF {
			i++
		}
		if i >= len(data) {
			return 0
		}
		marker := data[i]
		i++
		// 无长度的独立标记。
		if marker == 0xD8 || marker == 0xD9 || marker == 0x01 ||
			(marker >= 0xD0 && marker <= 0xD7) {
			continue
		}
		if i+2 > len(data) {
			return 0
		}
		length := int(binary.BigEndian.Uint16(data[i : i+2]))
		if length < 2 || i+length > len(data) {
			return 0
		}
		payload := data[i+2 : i+length]
		if marker == 0xE1 && len(payload) >= 6 && string(payload[:6]) == "Exif\x00\x00" {
			return orientationFromTIFF(payload[6:])
		}
		if marker == 0xDA { // 扫描数据开始，之后不再有元数据
			return 0
		}
		i += length
	}
	return 0
}

// orientationFromTIFF 读取 TIFF/Exif IFD0 中的 Orientation (0x0112)。
func orientationFromTIFF(b []byte) int {
	if len(b) < 8 {
		return 0
	}
	var bo binary.ByteOrder
	switch string(b[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 0
	}
	if bo.Uint16(b[2:4]) != 42 {
		return 0
	}
	off := int(bo.Uint32(b[4:8]))
	if off < 8 || off+2 > len(b) {
		return 0
	}
	count := int(bo.Uint16(b[off : off+2]))
	off += 2
	for n := 0; n < count; n++ {
		e := off + n*12
		if e+12 > len(b) {
			break
		}
		tag := bo.Uint16(b[e : e+2])
		typ := bo.Uint16(b[e+2 : e+4])
		num := bo.Uint32(b[e+4 : e+8])
		if tag != 0x0112 || typ != 3 || num != 1 {
			continue
		}
		v := bo.Uint16(b[e+8 : e+10])
		if v >= 1 && v <= 8 {
			return int(v)
		}
		return 0
	}
	return 0
}

// applyOrientation 将 EXIF 方向应用到已解码图像。
// 1=原图 2=水平翻转 3=旋转180° 4=垂直翻转
// 5=主对角线转置 6=顺时针90° 7=副对角线转置 8=逆时针90°
func applyOrientation(src image.Image, o int) image.Image {
	if src == nil || o < 2 || o > 8 {
		return src
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return src
	}
	dw, dh := w, h
	if o >= 5 {
		dw, dh = h, w
	}
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			var sx, sy int
			switch o {
			case 2:
				sx, sy = w-1-x, y
			case 3:
				sx, sy = w-1-x, h-1-y
			case 4:
				sx, sy = x, h-1-y
			case 5:
				sx, sy = y, x
			case 6:
				sx, sy = y, h-1-x
			case 7:
				sx, sy = w-1-y, h-1-x
			case 8:
				sx, sy = w-1-y, x
			}
			dst.Set(x, y, src.At(b.Min.X+sx, b.Min.Y+sy))
		}
	}
	return dst
}
