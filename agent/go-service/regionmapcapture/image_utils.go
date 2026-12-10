package regionmapcapture

import (
	"image"
	"image/draw"
)

// toRGBA 把任意 image.Image 转成 *image.RGBA；已经是 RGBA 时直接复用。
// 上游 #7820 移除 minicv 后，这里改用标准库 image/draw。
func toRGBA(img image.Image) *image.RGBA {
	if img == nil {
		return nil
	}
	if rgba, ok := img.(*image.RGBA); ok {
		return rgba
	}
	b := img.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), img, b.Min, draw.Src)
	return dst
}

// cropRGBA 按 rect 裁剪并返回左上角归零的新图；空交集返回 nil。
func cropRGBA(rgba *image.RGBA, rect image.Rectangle) *image.RGBA {
	if rgba == nil {
		return nil
	}
	clipped := rect.Intersect(rgba.Bounds())
	if clipped.Empty() {
		return nil
	}
	dst := image.NewRGBA(image.Rect(0, 0, clipped.Dx(), clipped.Dy()))
	draw.Draw(dst, dst.Bounds(), rgba, clipped.Min, draw.Src)
	return dst
}
