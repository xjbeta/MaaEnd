package regionmapcapture

import (
	"image"
	"math"
	"testing"
)

// 真实大地图截图的路径由测试环境提供；没有就跳过需要它的用例。
// 合成纹理测不出真问题：真实的图有大片平坦岩壁与水面，正是它们把
// 相关性稀释到阈值以下的。

// hash2 是一个非周期的确定性哈希，用来生成晶格值。
func hash2(x, y, seed uint32) uint8 {
	v := x*374761393 + y*668265263 + seed*2654435761
	v = (v ^ (v >> 13)) * 1274126177
	v = v ^ (v >> 16)
	return uint8(v % 256)
}

// valueNoise 在 (x, y) 处对给定晶格尺度做双线性插值的值噪声。
func valueNoise(x, y, scale int, seed uint32) float64 {
	lx, ly := x/scale, y/scale
	fx := float64(x%scale) / float64(scale)
	fy := float64(y%scale) / float64(scale)
	// 平滑插值，避免线性插值带来的方向性
	sx := fx * fx * (3 - 2*fx)
	sy := fy * fy * (3 - 2*fy)

	v00 := float64(hash2(uint32(lx), uint32(ly), seed))
	v10 := float64(hash2(uint32(lx+1), uint32(ly), seed))
	v01 := float64(hash2(uint32(lx), uint32(ly+1), seed))
	v11 := float64(hash2(uint32(lx+1), uint32(ly+1), seed))

	top := v00 + (v10-v00)*sx
	bot := v01 + (v11-v01)*sx
	return top + (bot-top)*sy
}

// makeTexture 造一张"像地图"的灰度图：多尺度非周期结构。
//
// 两个坑都踩过：
//   - (x*a+y*b)%c 这种有周期性，相关会出现多个等价峰，测出来的位移是随机的；
//   - 纯白噪声没有大尺度结构，降采样粗搜等于在噪声里瞎猜。
//
// 真实的图是"建筑块 + 道路 + 细节"，所以这里叠三个尺度的值噪声。
func makeTexture(w, h int) []uint8 {
	out := make([]uint8, w*h)
	for y := range h {
		for x := range w {
			coarse := valueNoise(x, y, 64, 1)
			mid := valueNoise(x, y, 16, 2)
			fine := valueNoise(x, y, 4, 3)
			v := coarse*0.55 + mid*0.3 + fine*0.15
			out[y*w+x] = uint8(math.Min(255, math.Max(0, v)))
		}
	}
	return out
}

// cropShifted 从大图里按 (ox, oy) 取一个 w×h 的窗口，模拟「视野移动到该处」。
func cropShifted(src []uint8, sw, sh, ox, oy, w, h int) []uint8 {
	out := make([]uint8, w*h)
	for y := range h {
		for x := range w {
			sx, sy := x+ox, y+oy
			if sx < 0 || sx >= sw || sy < 0 || sy >= sh {
				continue
			}
			out[y*w+x] = src[sy*sw+sx]
		}
	}
	return out
}

// probeShift 必须能把真实的拖动量找回来。
//
// 用例用的是生产步长本身（stepX / stepY）：模板固定取画面正中，
// 可测上限是 (安全区边长 − 模板边长) / 2，步长必须落在里面，
// 否则每屏都会走「测不出、按指令记」的兜底路径。
func TestProbeShiftFindsLargeOffset(t *testing.T) {
	const sw, sh = 2000, 1400
	src := makeTexture(sw, sh)
	w, h := mapCropW, mapCropH

	cases := []struct {
		name string
		want image.Point
	}{
		{"横向 stepX", image.Point{X: stepX}},
		{"纵向 stepY", image.Point{Y: stepY}},
		{"斜向", image.Point{X: -300, Y: 160}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// 视野朝 want 方向移动 → 内容在屏上朝反方向移
			a := cropShifted(src, sw, sh, 400, 400, w, h)
			b := cropShifted(src, sw, sh, 400+c.want.X, 400+c.want.Y, w, h)

			shift, score, ok := probeShift(a, b, c.want)
			if !ok {
				t.Fatalf("probeShift failed, score=%.4f", score)
			}
			if abs(shift.X+c.want.X) > 2 || abs(shift.Y+c.want.Y) > 2 {
				t.Fatalf("expected content shift %v, got %v (score=%.4f)",
					image.Point{X: -c.want.X, Y: -c.want.Y}, shift, score)
			}
		})
	}
}

// 同一张图必须测出零位移——否则「拖不动」的判断会永远为假。
func TestProbeShiftZeroOnIdentical(t *testing.T) {
	const sw, sh = 1400, 900
	src := makeTexture(sw, sh)
	w, h := mapCropW, mapCropH

	a := cropShifted(src, sw, sh, 200, 200, w, h)
	shift, score, ok := probeShift(a, a, image.Point{})
	if !ok {
		t.Fatalf("probeShift failed on identical frames, score=%.4f", score)
	}
	if shift.X != 0 || shift.Y != 0 {
		t.Fatalf("expected no shift, got %v", shift)
	}
}

// 两屏毫无关系时必须报「测不出」，而不是给一个碰巧过关的分数。
// 调用方会按指令步长记位移并继续，不会重拖。
func TestProbeShiftRejectsUnrelated(t *testing.T) {
	w, h := mapCropW, mapCropH
	a := makeTexture(w, h)
	b := make([]uint8, w*h)
	for i := range b {
		b[i] = uint8((i*37 + i/13) % 251)
	}
	if _, _, ok := probeShift(a, b, image.Point{X: stepX}); ok {
		t.Fatal("expected unrelated images to be reported as unmeasurable")
	}
}

// 平坦画面没有可用于对齐的信息，必须报「测不出」。
func TestProbeShiftRejectsFlatImage(t *testing.T) {
	w, h := mapCropW, mapCropH
	a := make([]uint8, w*h)
	for i := range a {
		a[i] = 128
	}
	if _, _, ok := probeShift(a, a, image.Point{}); ok {
		t.Fatal("expected a flat image to be reported as unmeasurable")
	}
}

func TestMeanAbsDiff(t *testing.T) {
	a := []uint8{10, 20, 30}
	b := []uint8{11, 20, 33}
	if got := meanAbsDiff(a, b); got < 1.3 || got > 1.4 {
		t.Fatalf("expected ~1.33, got %.4f", got)
	}
	if got := meanAbsDiff(a, []uint8{1}); got < 1e9 {
		t.Fatalf("mismatched lengths should be +Inf, got %.4f", got)
	}
}

func TestBlockVarianceSeparatesFlatFromTextured(t *testing.T) {
	const w, h, size = 60, 60, 20
	gray := make([]uint8, w*h)
	for i := range gray {
		gray[i] = 100
	}
	if v := blockVariance(gray, w, 0, 0, size); v != 0 {
		t.Fatalf("flat block should have zero variance, got %.4f", v)
	}
	for y := range h {
		for x := range w {
			gray[y*w+x] = uint8((x*37 + y*53) % 251)
		}
	}
	if v := blockVariance(gray, w, 10, 10, size); v < probeMinVariance {
		t.Fatalf("textured block variance %.1f should exceed threshold %.1f", v, probeMinVariance)
	}
}

// 扫描必须是「一行一行」的：panOnce 只移动一个步长，不再一路拖到边界。
// 这里只验证常量关系——真正的行数由设备实测决定。
// 拖动行程必须等于请求量，不能总是拖满整个安全区。
//
// 踩过的坑：swipe 以前忽略 stepX/stepY，永远从安全区一端拖到另一端
// （横向 820 px），而虚拟屏还会吞掉后半段，于是「指令 340」实测只有 164，
// 落盘坐标全靠兜底路径瞎猜。
func TestSwipeTravelMatchesRequest(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fx, fy   int
		wantSpan int
	}{
		{"横向 stepX", -stepX, 0, stepX},
		{"纵向 stepY", 0, -stepY, stepY},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x1, y1, x2, y2 := swipeEndpoints(tc.fx, tc.fy)
			span := max(abs(x2-x1), abs(y2-y1))
			if span != tc.wantSpan {
				t.Fatalf("travel %d, want %d (endpoints %v,%v -> %v,%v)", span, tc.wantSpan, x1, y1, x2, y2)
			}
		})
	}
}

// 行程超出安全区时必须整体平移回边界内，而不是缩短行程。
func TestSwipeStaysInsideSafeArea(t *testing.T) {
	for _, tc := range []struct{ fx, fy int }{
		{-stepX, 0}, {stepX, 0}, {0, -stepY}, {0, stepY},
		{-stepX, -stepY}, {stepX, stepY},
	} {
		x1, y1, x2, y2 := swipeEndpoints(tc.fx, tc.fy)
		for _, p := range [][2]int{{x1, y1}, {x2, y2}} {
			if p[0] < mapCropX+swipeInset || p[0] > mapCropX+mapCropW-swipeInset {
				t.Fatalf("finger dx=%d dy=%d: x=%d outside safe area", tc.fx, tc.fy, p[0])
			}
			if p[1] < mapCropY+swipeInset || p[1] > mapCropY+mapCropH-swipeInset {
				t.Fatalf("finger dx=%d dy=%d: y=%d outside safe area", tc.fx, tc.fy, p[1])
			}
		}
	}
}

// 模板固定在画面正中，可测位移上限必须是 (安全区边长 − 模板边长) / 2。
// 生产步长必须落在上限之内，否则每屏都只能走「测不出」的兜底路径。
func TestStepFitsProbeRange(t *testing.T) {
	tpl := probeSizes[0]
	if stepX > maxShiftX(tpl) {
		t.Fatalf("stepX %d exceeds measurable %d for template %d", stepX, maxShiftX(tpl), tpl)
	}
	if stepY > maxShiftY(tpl) {
		t.Fatalf("stepY %d exceeds measurable %d for template %d", stepY, maxShiftY(tpl), tpl)
	}
}

// 模板取画面正中，且必须完全避开右上角的「O.M.V.帝江号」舰船横幅。
//
// 这是本模块最容易复发的问题：横幅纹理强、位置固定，一旦被选成模板，
// 每屏都测出 ncc≈1.0、位移 (0,0)，整轮扫描被误判成「到顶」而提前结束
// （2026-12-01 12:52 那轮只落了 3 帧）。横幅在屏幕 (1060,70)-(1172,182)。
func TestProbeTemplateAvoidsFixedUI(t *testing.T) {
	const bannerX0, bannerY0, bannerX1, bannerY1 = 1060, 70, 1172, 182

	for _, size := range probeSizes {
		bx, by, ok := probeOrigin(size)
		if !ok {
			continue
		}
		// 转成屏幕坐标
		x0, y0 := bx+mapCropX, by+mapCropY
		x1, y1 := x0+size, y0+size
		if x0 < bannerX1 && x1 > bannerX0 && y0 < bannerY1 && y1 > bannerY0 {
			t.Fatalf("template %d at screen (%d,%d)-(%d,%d) overlaps the fixed banner (%d,%d)-(%d,%d)",
				size, x0, y0, x1, y1, bannerX0, bannerY0, bannerX1, bannerY1)
		}
	}

	// 同时必须落在画面正中附近：模板中心与屏幕中心的距离不超过半边长
	bx, by, ok := probeOrigin(probeSizes[0])
	if !ok {
		t.Fatalf("template %d does not fit", probeSizes[0])
	}
	scx := bx + mapCropX + probeSizes[0]/2
	scy := by + mapCropY + probeSizes[0]/2
	if abs(scx-screenW/2) > 2 || abs(scy-screenH/2) > 2 {
		t.Fatalf("template centre (%d,%d) is not the screen centre (%d,%d)",
			scx, scy, screenW/2, screenH/2)
	}
}

func TestScanStepsLeaveOverlap(t *testing.T) {
	if stepX >= mapCropW {
		t.Fatalf("stepX %d must stay below the safe width %d, or frames won't overlap", stepX, mapCropW)
	}
	if stepY >= mapCropH {
		t.Fatalf("stepY %d must stay below the safe height %d, or rows won't overlap", stepY, mapCropH)
	}
	// 重叠至少三成，PC 端才拼得起来
	if overlap := mapCropW - stepX; overlap*10 < mapCropW*3 {
		t.Fatalf("horizontal overlap %d px is under 30%% of %d", overlap, mapCropW)
	}
	if overlap := mapCropH - stepY; overlap*10 < mapCropH*3 {
		t.Fatalf("vertical overlap %d px is under 30%% of %d", overlap, mapCropH)
	}
}
