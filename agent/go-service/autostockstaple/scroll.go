package autostockstaple

import (
	"encoding/json"
	"fmt"
	"image"
	"sync"

	maa "github.com/MaaXYZ/maa-framework-go/v4"
	"github.com/rs/zerolog/log"
)

const (
	autoStockStapleScrollActionName = "AutoStockStapleScrollAction"
	defaultScrollGestureNode        = "AutoStockStapleSwipeGesture"
	scrollCardColumns               = 6
	scrollCardPitch                 = 267
	scrollTargetDistance            = 267
	scrollMinDistance               = 120
	scrollMaxDistance               = 330
	scrollDistanceTolerance         = 28
	scrollRewindThreshold           = 60
	scrollSignatureStep             = 8
	scrollSignatureChangeThreshold  = 0.08
)

var scrollCardColumnXs = [scrollCardColumns]int{86, 278, 470, 662, 854, 1046}

const (
	scrollCardStripWidth = 116
	scrollScanYMin       = 165
	scrollScanYMax       = 700
)

type scrollActionParam struct {
	GestureNode string `json:"gesture_node,omitempty"`
}

type scrollState struct {
	prevTops []int
	prevSig  []uint8
	lastCmd  int
	lastHits uint64
	lastTask int64
}

var (
	scrollStateMu sync.Mutex
	scrollStates  = map[string]*scrollState{}
)

var _ maa.CustomActionRunner = &AutoStockStapleScrollAction{}

// AutoStockStapleScrollAction 通过商品卡片顶边闭环控制下滑距离：
// 按一屏卡片行的 pitch 滑一步，滑少加距离、滑多加距离，避免每次只滑 100px 反复扫描。
type AutoStockStapleScrollAction struct{}

type scrollFrame struct {
	width  int
	height int
	gray   []uint8
	chroma []uint8
}

func newScrollFrame(img image.Image) *scrollFrame {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	f := &scrollFrame{
		width:  w,
		height: h,
		gray:   make([]uint8, w*h),
		chroma: make([]uint8, w*h),
	}
	if w <= 0 || h <= 0 {
		return f
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, b8, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			r8, g8, b8v := uint8(r>>8), uint8(g>>8), uint8(b8>>8)
			lo, hi := r8, r8
			if g8 < lo {
				lo = g8
			}
			if b8v < lo {
				lo = b8v
			}
			if g8 > hi {
				hi = g8
			}
			if b8v > hi {
				hi = b8v
			}
			f.gray[y*w+x] = uint8((299*uint32(r8) + 587*uint32(g8) + 114*uint32(b8v) + 500) / 1000)
			f.chroma[y*w+x] = hi - lo
		}
	}
	return f
}

func (f *scrollFrame) rowMean(y, x0, width int) float64 {
	if y < 0 || y >= f.height || x0 < 0 || x0+width > f.width {
		return 0
	}
	sum := 0
	for x := x0; x < x0+width; x++ {
		sum += int(f.gray[y*f.width+x])
	}
	return float64(sum) / float64(width)
}

// detectCardTops 检测浅灰圆角商品卡片的顶边 y 坐标。
// 已验证：6 列 x0 与 116px 顶边直边，连续 3 行中性浅灰 + 上方跳变。
func (f *scrollFrame) detectCardTops() []int {
	if f.width < 1200 || f.height < 700 {
		return nil
	}
	ymax := scrollScanYMax
	if ymax > f.height-4 {
		ymax = f.height - 4
	}
	type candidate struct {
		y        int
		goodCols int
	}
	var candidates []candidate
	for y := scrollScanYMin; y <= ymax; y++ {
		goodCols := 0
		for _, x0 := range scrollCardColumnXs {
			if x0+scrollCardStripWidth > f.width {
				continue
			}
			total := scrollCardStripWidth * 3
			neutral := 0
			sum, sumSq := 0, 0
			for yy := y; yy < y+3; yy++ {
				row := yy * f.width
				for x := x0; x < x0+scrollCardStripWidth; x++ {
					g := int(f.gray[row+x])
					ch := f.chroma[row+x]
					sum += g
					sumSq += g * g
					if ch <= 4 && g >= 232 && g <= 244 {
						neutral++
					}
				}
			}
			if neutral*100 < total*93 {
				continue
			}
			mean := float64(sum) / float64(total)
			if mean <= 234.5 {
				continue
			}
			variance := float64(sumSq)/float64(total) - mean*mean
			if variance >= 16 {
				continue
			}
			prevMean := f.rowMean(y-1, x0, scrollCardStripWidth)
			if prevMean < 180 || mean-prevMean < 8 {
				continue
			}
			goodCols++
		}
		if goodCols >= 2 {
			candidates = append(candidates, candidate{y: y, goodCols: goodCols})
		}
	}
	var tops []int
	for i := 0; i < len(candidates); {
		best := candidates[i]
		j := i + 1
		for j < len(candidates) && candidates[j].y-best.y <= 3 {
			if candidates[j].goodCols > best.goodCols {
				best = candidates[j]
			}
			j++
		}
		// 卡片顶边下方约 28px 处标签结束后的均匀带也可能命中，
		// 卡片行间距至少 240px，因此合并间距小于 120px 的相邻候选。
		if len(tops) == 0 || best.y-tops[len(tops)-1] >= 120 {
			tops = append(tops, best.y)
		}
		i = j
	}
	return tops
}

func (f *scrollFrame) signature() []uint8 {
	if f == nil || f.width == 0 || f.height == 0 {
		return nil
	}
	var sig []uint8
	for y := 0; y < f.height; y += scrollSignatureStep {
		row := y * f.width
		for x := 0; x < f.width; x += scrollSignatureStep {
			sig = append(sig, f.gray[row+x])
		}
	}
	return sig
}

func scrollContentChanged(prev, curr []uint8) bool {
	if len(prev) == 0 || len(prev) != len(curr) {
		return true
	}
	changed := 0
	for i := range prev {
		d := int(prev[i]) - int(curr[i])
		if d < 0 {
			d = -d
		}
		if d > 12 {
			changed++
		}
	}
	return float64(changed)/float64(len(prev)) > scrollSignatureChangeThreshold
}

// estimateScrollShift 用前后两帧卡片顶边位置估算实际滚动距离（像素）。
// 卡片行按固定 pitch 周期排列，边框相位相同的位移等价于相差整数倍 pitch，
// 因此按相位归一后，取最接近上一次指令距离的那个实际位移。
// 返回 ok=false 表示没有可用顶边或无法匹配。
func estimateScrollShift(prevTops, currTops []int, expected int, contentChanged bool) (int, bool) {
	if len(prevTops) == 0 || len(currTops) == 0 {
		return 0, false
	}
	const tol = 4
	phaseMatches := map[int]int{}
	for _, p := range prevTops {
		for _, c := range currTops {
			d := p - c
			if d < -scrollCardPitch*2 || d > scrollCardPitch*2 {
				continue
			}
			matches := 0
			for _, c2 := range currTops {
				for _, p2 := range prevTops {
					diff := p2 - d - c2
					if diff < 0 {
						diff = -diff
					}
					if diff <= tol {
						matches++
						break
					}
				}
			}
			if matches == 0 {
				continue
			}
			phase := d % scrollCardPitch
			if phase < 0 {
				phase += scrollCardPitch
			}
			if matches > phaseMatches[phase] {
				phaseMatches[phase] = matches
			}
		}
	}
	if len(phaseMatches) == 0 {
		return 0, false
	}

	bestShift, bestMatches, bestDiff := 0, -1, 1<<30
	for phase, matches := range phaseMatches {
		// 在 phase + k*pitch 中选择最接近上一次指令距离的代表值。
		rep := phase
		for rep-scrollCardPitch >= -scrollDistanceTolerance {
			rep -= scrollCardPitch
		}
		candidates := []int{rep, rep + scrollCardPitch, rep + scrollCardPitch*2}
		chosen := candidates[0]
		chosenDiff := 1 << 30
		for _, cand := range candidates {
			if cand < 0 || cand > scrollCardPitch*2 {
				continue
			}
			diff := cand - expected
			if diff < 0 {
				diff = -diff
			}
			if diff < chosenDiff {
				chosen, chosenDiff = cand, diff
			}
		}
		if phase == 0 && !contentChanged {
			chosen = 0
			chosenDiff = expected
		}
		if matches > bestMatches || (matches == bestMatches && chosenDiff < bestDiff) {
			bestShift, bestMatches, bestDiff = chosen, matches, chosenDiff
		}
	}
	if bestMatches < 0 {
		return 0, false
	}
	return bestShift, true
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func (a *AutoStockStapleScrollAction) Run(ctx *maa.Context, arg *maa.CustomActionArg) bool {
	if ctx == nil || arg == nil {
		return false
	}
	if ctx.GetTasker() == nil || ctx.GetTasker().GetController() == nil {
		log.Warn().Str("component", autoStockStapleScrollActionName).Str("node", arg.CurrentTaskName).Msg("controller unavailable, scroll action skipped")
		return false
	}
	param := scrollActionParam{}
	if arg.CustomActionParam != "" {
		if err := json.Unmarshal([]byte(arg.CustomActionParam), &param); err != nil {
			log.Warn().Err(err).Str("component", autoStockStapleScrollActionName).Str("param", arg.CustomActionParam).Msg("invalid scroll action param, using defaults")
		}
	}
	if param.GestureNode == "" {
		param.GestureNode = defaultScrollGestureNode
	}

	img, err := ctx.GetTasker().GetController().CacheImage()
	if err != nil || img == nil {
		log.Warn().Err(err).Str("component", autoStockStapleScrollActionName).Str("node", arg.CurrentTaskName).Msg("current frame unavailable, using default swipe")
		_ = runScrollGesture(ctx, param.GestureNode, scrollTargetDistance)
		return false
	}
	frame := newScrollFrame(img)
	tops := frame.detectCardTops()
	sig := frame.signature()

	key := arg.CurrentTaskName
	if key == "" {
		key = param.GestureNode
	}
	hitCount, _ := ctx.GetHitCount(arg.CurrentTaskName)

	scrollStateMu.Lock()
	st := scrollStates[key]
	if st == nil {
		st = &scrollState{lastCmd: scrollTargetDistance}
		scrollStates[key] = st
	}
	reset := false
	if st.lastTask != arg.TaskID && st.lastTask != 0 {
		reset = true
	}
	if hitCount <= 1 && (st.lastHits >= hitCount || st.lastTask != arg.TaskID) {
		reset = true
	}
	if reset {
		st.prevTops = nil
		st.prevSig = nil
		st.lastCmd = scrollTargetDistance
	}
	st.lastTask = arg.TaskID
	st.lastHits = hitCount

	cmd := st.lastCmd
	if cmd <= 0 {
		cmd = scrollTargetDistance
	}
	if len(tops) == 0 {
		log.Warn().Str("component", autoStockStapleScrollActionName).Str("node", arg.CurrentTaskName).
			Int("cmd_distance", cmd).Msg("no card top edge detected; fallback to fixed swipe")
	} else if len(st.prevTops) > 0 {
		changed := scrollContentChanged(st.prevSig, sig)
		if shift, ok := estimateScrollShift(st.prevTops, tops, st.lastCmd, changed); ok {
			diff := shift - scrollTargetDistance
			status := "aligned"
			switch {
			case shift == 0:
				status = "no_movement"
			case diff < -scrollDistanceTolerance:
				status = "under_scrolled"
				cmd = clampInt(cmd+(scrollTargetDistance-shift), scrollMinDistance, scrollMaxDistance)
			case diff > scrollDistanceTolerance:
				status = "over_scrolled"
				cmd = clampInt(cmd-(shift-scrollTargetDistance), scrollMinDistance, scrollMaxDistance)
			}
			log.Info().Str("component", autoStockStapleScrollActionName).Str("node", arg.CurrentTaskName).
				Ints("prev_tops", st.prevTops).Ints("curr_tops", tops).
				Int("actual_shift", shift).Int("target_shift", scrollTargetDistance).
				Str("scroll_status", status).Int("next_cmd_distance", cmd).Msg("card border scroll measured")
			// 滑过头过多可能让上一行的卡片顶边被标题栏遮住，立即反向补滑回目标位置，
			// 下一轮扫描仍能看到完整行；此时状态保留滑动前基线，下一轮按「已到目标」结算。
			if shift > scrollTargetDistance+scrollRewindThreshold {
				rewind := clampInt(shift-scrollTargetDistance, 20, 200)
				log.Warn().Str("component", autoStockStapleScrollActionName).Str("node", arg.CurrentTaskName).
					Int("actual_shift", shift).Int("rewind_distance", rewind).Msg("overscrolled too far, rewinding list")
				if err := runReverseScrollGesture(ctx, param.GestureNode, rewind); err != nil {
					log.Error().Err(err).Str("component", autoStockStapleScrollActionName).Str("node", arg.CurrentTaskName).
						Int("rewind_distance", rewind).Msg("rewind gesture failed")
					scrollStateMu.Unlock()
					return false
				}
				st.lastCmd = cmd
				scrollStateMu.Unlock()
				return true
			}
		} else {
			log.Info().Str("component", autoStockStapleScrollActionName).Str("node", arg.CurrentTaskName).
				Ints("prev_tops", st.prevTops).Ints("curr_tops", tops).
				Int("cmd_distance", cmd).Msg("card border shift unmatched; keep command distance")
		}
	}

	if err := runScrollGesture(ctx, param.GestureNode, cmd); err != nil {
		log.Error().Err(err).Str("component", autoStockStapleScrollActionName).Str("node", arg.CurrentTaskName).
			Int("cmd_distance", cmd).Msg("scroll gesture failed")
		scrollStateMu.Unlock()
		return false
	}
	st.prevTops = tops
	st.prevSig = sig
	st.lastCmd = cmd
	scrollStateMu.Unlock()
	return true
}

func runScrollGesture(ctx *maa.Context, gestureNode string, distance int) error {
	distance = clampInt(distance, scrollMinDistance, scrollMaxDistance)
	const (
		startX   = 640
		startY   = 560
		duration = 600
		endHold  = 200
	)
	endY := startY - distance
	override := map[string]any{
		gestureNode: map[string]any{
			"action": map[string]any{
				"type": "Swipe",
				"param": map[string]any{
					"begin":    []int{startX, startY},
					"end":      []int{startX, endY},
					"duration": duration,
					"end_hold": endHold,
				},
			},
		},
	}
	if _, err := ctx.RunAction(gestureNode, maa.Rect{0, 0, 0, 0}, "", override); err != nil {
		return fmt.Errorf("run gesture %s: %w", gestureNode, err)
	}
	return nil
}

func runReverseScrollGesture(ctx *maa.Context, gestureNode string, distance int) error {
	distance = clampInt(distance, 20, 200)
	const (
		startX   = 640
		startY   = 300
		duration = 450
		endHold  = 200
	)
	override := map[string]any{
		gestureNode: map[string]any{
			"action": map[string]any{
				"type": "Swipe",
				"param": map[string]any{
					"begin":    []int{startX, startY},
					"end":      []int{startX, startY + distance},
					"duration": duration,
					"end_hold": endHold,
				},
			},
		},
	}
	if _, err := ctx.RunAction(gestureNode, maa.Rect{0, 0, 0, 0}, "", override); err != nil {
		return fmt.Errorf("run reverse gesture %s: %w", gestureNode, err)
	}
	return nil
}
