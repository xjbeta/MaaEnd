package regionmapcapture

import (
	"image"
	"image/png"
	"os"
	"testing"

	"github.com/MaaXYZ/MaaEnd/agent/go-service/pkg/minicv"
)

// 用真实大地图截图做回归：合成图再多也测不出真实地图的平坦区、网格纹理
// 和 UI 遮挡。设置 RM_FRAME 指向一张 1280×720 实机截图才会跑。
//
//	RM_FRAME=/path/frame_00.png go test ./regionmapcapture/ -run RealFrame -v
func loadRealGray(t *testing.T) []uint8 {
	t.Helper()
	path := os.Getenv("RM_FRAME")
	if path == "" {
		t.Skip("RM_FRAME not set, skipping real-frame test")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	rgba := minicv.ImageConvertRGBA(img)
	if rgba.Rect.Dx() != 1280 || rgba.Rect.Dy() != 720 {
		t.Fatalf("expected 1280x720, got %v", rgba.Rect)
	}
	// 取安全区，与生产路径一致
	return grayscale(minicv.ImageCropRect(rgba, image.Rect(mapCropX, mapCropY, mapCropX+mapCropW, mapCropY+mapCropH)))
}

// 真实地图上取两个已知偏移的窗口，位移必须能精确找回。
//
// 注意：不能直接把 900×520 的真实图平移后与自身比较——平移会让边缘补 0，
// 那片黑边在真实拖动里并不存在，会污染相关计算。所以先把它贴进一张更大的
// 画布中央，再从画布上取窗口。
func TestRealFrameKnownOffsets(t *testing.T) {
	gray := loadRealGray(t)
	w, h := mapCropW, mapCropH

	const pw, ph = 1600, 1200
	canvas := make([]uint8, pw*ph)
	ox, oy := (pw-w)/2, (ph-h)/2
	for y := range h {
		copy(canvas[(oy+y)*pw+ox:(oy+y)*pw+ox+w], gray[y*w:(y+1)*w])
	}

	for _, want := range []image.Point{{0, 0}, {-120, 0}, {90, -60}, {-260, 140}} {
		a := cropShifted(canvas, pw, ph, ox, oy, w, h)
		b := cropShifted(canvas, pw, ph, ox+want.X, oy+want.Y, w, h)
		// want 是视野移动方向；屏幕上的内容位移与之相反
		shift, score, ok := probeShift(a, b, want)
		if !ok {
			t.Fatalf("offset %v: no match found, score=%.4f", want, score)
		}
		if abs(shift.X+want.X) > 2 || abs(shift.Y+want.Y) > 2 {
			t.Fatalf("view moved %v, expected content shift %v, got %v (score=%.4f)",
				want, image.Point{X: -want.X, Y: -want.Y}, shift, score)
		}
	}
}

// 纵向步长是实际会用到的那一档（stepY），必须能测出来。
// 旧实现的可测上限只有 ±384，超出后必然落到假峰；这条把上限钉住。
func TestRealFrameVerticalStep(t *testing.T) {
	gray := loadRealGray(t)
	w, h := mapCropW, mapCropH

	const pw, ph = 1600, 1400
	canvas := make([]uint8, pw*ph)
	ox, oy := (pw-w)/2, (ph-h)/2
	for y := range h {
		copy(canvas[(oy+y)*pw+ox:(oy+y)*pw+ox+w], gray[y*w:(y+1)*w])
	}

	// 视野上移 stepY。want 是视野方向，所以是 -stepY（负 = 看更上面），
	// 此时内容在屏上向下移动 stepY，模板应出现在 by+stepY。
	a := cropShifted(canvas, pw, ph, ox, oy, w, h)
	b := cropShifted(canvas, pw, ph, ox, oy-stepY, w, h)
	shift, score, ok := probeShift(a, b, image.Point{Y: -stepY})
	if !ok {
		t.Fatalf("stepY=%d: no match found, score=%.4f", stepY, score)
	}
	// 视野上移 → 内容下移
	if abs(shift.X) > 2 || abs(shift.Y-stepY) > 2 {
		t.Fatalf("stepY=%d: expected content shift (0,%d), got %v (score=%.4f)", stepY, stepY, shift, score)
	}
}

// 同一张图必须测出零位移——否则「拖不动」的判断会永远为假，
// 扫描会在地图边界外一路拖下去。
func TestRealFrameIdentical(t *testing.T) {
	gray := loadRealGray(t)
	shift, score, ok := probeShift(gray, gray, image.Point{})
	if !ok {
		t.Fatalf("identical frames rejected, score=%.4f", score)
	}
	if shift.X != 0 || shift.Y != 0 {
		t.Fatalf("identical frames should give zero shift, got %v", shift)
	}
}

// 相邻两帧的真实位移必须能被测出（ncc >= minProbeNCC），否则每屏都会走
// 「按指令步长记」的兜底路径，拼接只能靠猜。
//
//	RM_PAIR=/dir/with/frame_00.png go test ./regionmapcapture/ -run RealPair -v
func TestRealPairShiftIsMeasurable(t *testing.T) {
	dir := os.Getenv("RM_PAIR")
	if dir == "" {
		t.Skip("RM_PAIR not set, skipping real-pair test")
	}
	load := func(name string) []uint8 {
		f, err := os.Open(dir + "/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		img, err := png.Decode(f)
		if err != nil {
			t.Fatalf("decode %s: %v", name, err)
		}
		rgba := minicv.ImageConvertRGBA(img)
		return grayscale(minicv.ImageCropRect(rgba, image.Rect(mapCropX, mapCropY, mapCropX+mapCropW, mapCropY+mapCropH)))
	}

	a, b := load("frame_00.png"), load("frame_01.png")
	shift, score, ok := probeShift(a, b, image.Point{X: -stepX})
	if !ok {
		t.Fatalf("real adjacent frames unmeasurable, score=%.4f (minProbeNCC=%.2f)", score, minProbeNCC)
	}
	t.Logf("real pair: shift=%v ncc=%.4f (minProbeNCC=%.2f)", shift, score, minProbeNCC)
	if shift.X == 0 && shift.Y == 0 {
		t.Fatal("real adjacent frames with visible movement must not match at zero shift")
	}
}
