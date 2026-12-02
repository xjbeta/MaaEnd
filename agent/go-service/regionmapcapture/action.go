// Package regionmapcapture 把大地图按固定缩放铺成网格逐屏截图，供离线读出滑索连线。
//
// 为什么这块放在 Go 里：拖几下、拖到没得拖、什么时候停，全都要看画面才能决定，
// Pipeline 的节点图表达不了这种循环。界面跳转、筛选、缩放仍然留在 Pipeline。
//
// 这里只负责采集：逐屏落盘 + 记下实测位移。拼接交给 PC 做——手机上一次留 20 多张
// 整屏图会把内存和误差一起放大，而 PC 那边可以做全局优化和对照底图验收。
//
// 一条设计前提：**拖动不需要精确**。只要相邻两屏还留着三成以上重叠，
// PC 端就能靠特征点拼起来。所以这里只回答「画面动没动」，不追求亚像素位移；
// 测不准时宁可按指令步长记，也绝不重拖——重拖会把地图甩出视野，那才是灾难。
package regionmapcapture

import (
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/MaaXYZ/MaaEnd/agent/go-service/pkg/fsutil"
	"github.com/MaaXYZ/MaaEnd/agent/go-service/pkg/i18n"
	"github.com/MaaXYZ/MaaEnd/agent/go-service/pkg/maafocus"
	"github.com/MaaXYZ/MaaEnd/agent/go-service/pkg/minicv"
	maa "github.com/MaaXYZ/maa-framework-go/v4"
	"github.com/rs/zerolog/log"
)

const (
	componentName = "RegionMapCapture"

	defaultOutputDir = "debug/regionmap"
	defaultMaxPages  = 48

	// 地图安全区：避开左上标题、左侧任务栏、底部按钮与右下「地区总览」。
	// 只用于估位移，截图本身始终是整屏。
	mapCropX = 300
	mapCropY = 70
	mapCropW = 900
	mapCropH = 520

	// 基准分辨率。取模板的正方形按屏幕短边算，所以要知道整屏多大。
	screenW = 1280
	screenH = 720

	// 拖动线段两端各留这么多，避免起手压在面板边缘或图标上被控件吃掉
	swipeInset = 40

	// 单次位移。**模板固定取画面正中**，可测上限取决于屏幕中心到安全区边界的距离
	// （基准 1280×720、安全区 300,70,900,520）：
	//   横向 640−300 = 340，扣掉模板一半 56 → 284；
	//   纵向 360−70 = 290，扣掉模板一半 56 → 174。
	// 步长必须**留出余量**落在上限之内，否则实测稍有波动就测不出来，
	// 每屏都会退回「按指令记」的兜底路径。
	//
	// 同时相邻两屏要留 ≥30% 重叠（横向 ≤630、纵向 ≤364），才能拼起来。
	// 取 240 / 150：横向重叠 73%、纵向重叠 71%，余量 44 / 24。
	stepX = 240
	stepY = 150

	// 拖动方式：分步触摸，不用 PostSwipe（整段一次性下发，虚拟屏常丢后半段）
	swipeSteps       = 10
	swipeStartHoldMs = 80
	swipeStepMs      = 24
	swipeEndHoldMs   = 120

	// 拖完等画面静止：连拍两张差小于阈值才算停稳
	settlePollMs  = 160
	settleTries   = 14
	settleMaxDiff = 1.2

	// 位移小于这个值就当「画面没动」，即已到地图边界
	stallPx = 12

	// 连续这么多次拖不动才认为到边。一次不动可能是虚拟屏吞了拖动，
	// 直接判到边会让整轮扫描提前结束。
	stallSteps = 3

	// 单条边最多拖这么多下，防止在地图上绕圈。
	// 步长缩到 240/150 后，横向要走完整个园区约 5~6 步，16 够用。
	maxStepsPerEdge = 16
	// 最多扫这么多行。纵向步长 150、安全区高 520，园区纵向跨度约 3~4 屏。
	maxRows = 12
	// 单轮最多落这么多帧。步长变小后帧数变多，给足余量。
	maxPagesList = 160

	// 位移探测：只取画面正中一小块当基准。
	//
	// 以前拿整幅安全区当模板做相关，可测范围被「图幅 − 模板」卡死在 ±384 px，
	// 而纵向一次拖 440 px 就超了。超出范围后算法只能在窗口里挑一个假峰，
	// 分数恒定在 0.45 / 0.53，然后被当成「没动」→ 重拖 → 地图被甩出视野。
	//
	// 现在模板固定在画面正中，可测上限 = 屏幕中心到安全区边界 − 模板一半，是硬约束；
	// 装不下就退到更小的一档模板（真实地图上 112 已经够用，退档只是保险）。
	//
	// 模板正方形离安全区边界至少留这么多，避开固定 UI 带（标题、帝江号横幅、底部按钮）
	probeEdgePad = 40
	// 粗搜降采样倍数
	probeCoarse = 4
	// 块内方差下限，低于它认为这块太平坦、不拿来当基准
	probeMinVariance = 100.0
	// 低于这个相关度就认为没对上，按指令步长记位移
	minProbeNCC = 0.55
)

// probeSizes 是探测模板的边长候选，从大到小。
//
// 可测上限 = (安全区边长 − 模板边长) / 2，是硬约束，所以模板尺寸按本次位移量挑：
// 先用最大的，装不下或测不准再退到更小的一档。
var probeSizes = [...]int{112, 80, 64}

// Param 是自定义动作参数。刻意保持最小：只留输出目录与页数上限。
type Param struct {
	OutputDir string `json:"output_dir,omitempty"`
	MaxPages  int    `json:"max_pages,omitempty"`
}

// Action 把当前大地图逐屏截图，落盘并记下每屏相对第一屏的实测位移。
type Action struct{}

var _ maa.CustomActionRunner = &Action{}

// shot 是一屏的落盘结果。像素不留在内存里，只留测位移需要的那一份灰度图。
type shot struct {
	file string
	// 相对第一屏的累计位移（内容坐标系：正值表示看到更右/更下）
	ox int
	oy int
	// 判定「画面有没有动」用的灰度图（已裁到安全区）
	gray []uint8
}

// Run 假定调用时已经：在地图界面、只显示滑索、缩到最小、筛选面板已收起。
func (a *Action) Run(ctx *maa.Context, arg *maa.CustomActionArg) bool {
	if ctx == nil || arg == nil {
		log.Error().Str("component", componentName).Msg("nil context or arg")
		return false
	}

	param := parseParam(arg.CustomActionParam)
	ctrl := ctx.GetTasker().GetController()

	outDir := fsutil.UserDataPath(param.OutputDir)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		log.Error().Err(err).Str("component", componentName).Str("dir", outDir).Msg("failed to create output dir")
		return false
	}
	if err := clearOldFrames(outDir); err != nil {
		log.Warn().Err(err).Str("component", componentName).Msg("failed to clear old frames")
	}

	maafocus.Print(ctx, i18n.T("regionmapcapture.focus.start"))

	first, ok := captureSettled(ctrl, outDir, 0)
	if !ok {
		return false
	}
	shots := []shot{first}

	// 先退到左下角。分两次轴对齐地拖，比一次斜拖更可靠：
	// 斜拖时两个方向同时受限，容易只动一个轴。
	panToEdge(ctrl, outDir, &shots, -stepX, 0, param.MaxPages)
	panToEdge(ctrl, outDir, &shots, 0, stepY, param.MaxPages)

	// 蛇形扫描：一行扫到头，**只上移一行**，反向再扫。
	//
	// 以前这里调 panUntilStall 上移，它会一直拖到拖不动为止，等于一次冲到顶：
	// 行与行之间没有重叠，拼不起来，也正是「一下往上拖太多」的来源。
	rightward := true
	for row := 0; row < maxRows && len(shots) < param.MaxPages; row++ {
		dcx := stepX
		if !rightward {
			dcx = -stepX
		}
		panToEdge(ctrl, outDir, &shots, dcx, 0, param.MaxPages)
		if len(shots) >= param.MaxPages {
			break
		}

		moved, ok := panOnce(ctrl, outDir, &shots, 0, -stepY)
		if !ok || !moved {
			// 到顶了
			break
		}
		rightward = !rightward
	}

	if err := writeManifest(outDir, shots); err != nil {
		log.Error().Err(err).Str("component", componentName).Msg("failed to write manifest")
		return false
	}

	log.Info().
		Str("component", componentName).
		Int("frames", len(shots)).
		Int("span_x", spanOf(shots, true)).
		Int("span_y", spanOf(shots, false)).
		Msg("capture finished")

	maafocus.Print(ctx, i18n.T("regionmapcapture.focus.done", len(shots), outDir))
	return true
}

// spanOf 返回所有帧在某个轴上的覆盖跨度，用来一眼看出有没有漏扫。
func spanOf(shots []shot, horizontal bool) int {
	if len(shots) == 0 {
		return 0
	}
	lo, hi := math.MaxInt, math.MinInt
	for _, s := range shots {
		v := s.oy
		if horizontal {
			v = s.ox
		}
		lo = min(lo, v)
		hi = max(hi, v)
	}
	return hi - lo
}

func parseParam(raw string) Param {
	param := Param{}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &param); err != nil {
			log.Warn().Err(err).Str("component", componentName).Str("raw", raw).Msg("failed to parse params, using defaults")
			param = Param{}
		}
	}
	if param.OutputDir == "" {
		param.OutputDir = defaultOutputDir
	}
	if param.MaxPages <= 0 {
		param.MaxPages = defaultMaxPages
	}
	if param.MaxPages > maxPagesList {
		param.MaxPages = maxPagesList
	}
	return param
}

// clearOldFrames 清掉上一轮的截图，避免两轮的帧混在一起。
func clearOldFrames(outDir string) error {
	entries, err := os.ReadDir(outDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || (filepath.Ext(name) != ".png" && name != "manifest.json") {
			continue
		}
		if err := os.Remove(filepath.Join(outDir, name)); err != nil {
			return err
		}
	}
	return nil
}

// panToEdge 朝一个方向连续拖，直到**连续 stallSteps 次**画面都不动（到边）。
//
// 一次不动就收手是不行的：虚拟屏偶尔会吞掉整次拖动，画面纹丝不动，
// 这时若直接判「到边」，整轮扫描就提前结束了。多给几次机会，
// 代价只是几次空拖，而误判的代价是少扫一大片区域。
func panToEdge(ctrl *maa.Controller, outDir string, shots *[]shot, dcx, dcy, maxPages int) bool {
	stalls := 0
	for range maxStepsPerEdge {
		if len(*shots) >= maxPages {
			return true
		}
		moved, ok := panOnce(ctrl, outDir, shots, dcx, dcy)
		if !ok {
			return false
		}
		if moved {
			stalls = 0
			continue
		}
		stalls++
		if stalls >= stallSteps {
			return true
		}
	}
	return true
}

// panOnce 朝 (dcx, dcy) 拖一次并截一屏；moved=false 表示画面没动（到边了）。
// 坐标按「内容方向」：dcx 为正表示看更右边，dcy 为正表示看更下边。
//
// **只拖一次，不重试。** 这是本模块最容易写错的地方：以前测不准就重拖三遍，
// 而 panToEdge 又要求连续三次不动才收手，于是一个方向被拖了九次，
// 地图直接被甩出视野（12:03 那轮就是这样，189 条重试日志、只成功 2 次）。
// 拼接不需要那么准，丢掉一屏远比重拖九次划算。
func panOnce(ctrl *maa.Controller, outDir string, shots *[]shot, dcx, dcy int) (bool, bool) {
	prev := (*shots)[len(*shots)-1]

	// 手指与内容反向
	if !swipe(ctrl, -dcx, -dcy) {
		return false, false
	}

	rgba, gray, ok := grabSettled(ctrl)
	if !ok {
		return false, false
	}

	shift, score, measured := probeShift(prev.gray, gray, image.Point{X: dcx, Y: dcy})

	var moved bool
	if measured {
		moved = abs(shift.X) >= stallPx || abs(shift.Y) >= stallPx
	} else {
		// 测不出来：既不能当成「没动」而结束整轮扫描，也不能重拖。
		// 按指令步长记位移，这一屏照收——拼接时靠重叠纠正。
		shift = image.Point{X: -dcx, Y: -dcy}
		moved = true
		log.Warn().
			Str("component", componentName).
			Int("want_dx", dcx).
			Int("want_dy", dcy).
			Float64("ncc", score).
			Msg("shift not measurable, keeping the frame and assuming the commanded step")
	}

	if !moved {
		log.Info().
			Str("component", componentName).
			Int("want_dx", dcx).
			Int("want_dy", dcy).
			Int("content_dx", shift.X).
			Int("content_dy", shift.Y).
			Float64("ncc", score).
			Msg("map did not move")
		return false, true
	}

	// 内容在屏上往左移了 shift.X，说明看到的是更右边的区域
	ox := prev.ox - shift.X
	oy := prev.oy - shift.Y

	name := fmt.Sprintf("frame_%02d.png", len(*shots))
	if err := writePNG(filepath.Join(outDir, name), rgba); err != nil {
		log.Error().Err(err).Str("component", componentName).Msg("failed to save frame")
		return false, false
	}

	log.Info().
		Str("component", componentName).
		Int("want_dx", dcx).
		Int("want_dy", dcy).
		Int("content_dx", shift.X).
		Int("content_dy", shift.Y).
		Int("origin_x", ox).
		Int("origin_y", oy).
		Float64("ncc", score).
		Bool("measured", measured).
		Msg("map shifted")

	*shots = append(*shots, shot{file: name, ox: ox, oy: oy, gray: gray})
	return true, true
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// swipeEndpoints 给出一次拖动的手指起止点。
//
// 行程等于请求量，以安全区正中为对称中心；超出安全区就整体平移回边界内，
// 保持行程不变（而不是缩短它）。
func swipeEndpoints(fingerDx, fingerDy int) (x1, y1, x2, y2 int) {
	cx, cy := mapCropX+mapCropW/2, mapCropY+mapCropH/2
	x1, y1 = cx-fingerDx/2, cy-fingerDy/2
	x2, y2 = cx+fingerDx/2, cy+fingerDy/2

	x1, x2 = clampPair(x1, x2, mapCropX+swipeInset, mapCropX+mapCropW-swipeInset)
	y1, y2 = clampPair(y1, y2, mapCropY+swipeInset, mapCropY+mapCropH-swipeInset)
	return x1, y1, x2, y2
}

// swipe 用分步触摸拖动地图，行程按请求的**内容位移量**给。
//
// 不用 PostSwipe：它把整段行程当成一次事件下发，虚拟屏在 Android 13 上
// 经常只处理开头一小段就丢掉其余部分——实测横向能动、纵向完全不动。
// 改成「按下 → 分小步移动 → 抬起」，每步等系统确认，位移才稳定。
//
// fingerDx/fingerDy 是手指方向（与内容方向相反），幅度即要走的像素数。
// 以前这里总是从安全区一端拖到另一端（横向 820 px、纵向 440 px），
// 完全不看 stepX/stepY：指令 340 实际走 820，虚拟屏再吞掉后半段，
// 于是「指令」与「实测」彻底脱钩（实测只有 164 / 352）。现在行程按请求量给，
// 命令与实测至少同一量级；真被吞了，以 probeShift 实测的位移为准。
func swipe(ctrl *maa.Controller, fingerDx, fingerDy int) bool {
	if fingerDx == 0 && fingerDy == 0 {
		return true
	}

	// 以安全区正中为对称中心，行程即请求量
	x1, y1, x2, y2 := swipeEndpoints(fingerDx, fingerDy)

	const contact = 0
	const pressure = 1

	if job, err := ctrl.PostTouchDown(contact, int32(x1), int32(y1), pressure); err != nil || job == nil || !job.Wait().Success() {
		log.Error().
			Str("component", componentName).
			Int("x", x1).Int("y", y1).
			Msg("touch down failed")
		return false
	}

	// 按下后停一下，让游戏识别为「开始拖动」而不是点击
	time.Sleep(swipeStartHoldMs * time.Millisecond)

	for i := 1; i <= swipeSteps; i++ {
		x := x1 + (x2-x1)*i/swipeSteps
		y := y1 + (y2-y1)*i/swipeSteps
		if job, err := ctrl.PostTouchMove(contact, int32(x), int32(y), pressure); err != nil || job == nil || !job.Wait().Success() {
			log.Error().
				Str("component", componentName).
				Int("step", i).Int("x", x).Int("y", y).
				Msg("touch move failed")
			// 抬起手指，避免留下按住状态
			if upJob, upErr := ctrl.PostTouchUp(contact); upErr == nil && upJob != nil {
				upJob.Wait()
			}
			return false
		}
		time.Sleep(swipeStepMs * time.Millisecond)
	}

	// 抬起前停一下，避免被当成甩动（fling）而带出惯性
	time.Sleep(swipeEndHoldMs * time.Millisecond)
	if job, err := ctrl.PostTouchUp(contact); err != nil || job == nil || !job.Wait().Success() {
		log.Error().Str("component", componentName).Msg("touch up failed")
		return false
	}
	return true
}

// grab 截一屏并返回整屏 RGBA 与安全区灰度，不落盘。
func grab(ctrl *maa.Controller) (*image.RGBA, []uint8, bool) {
	job, err := ctrl.PostScreencap()
	if err != nil || job == nil || !job.Wait().Success() {
		log.Error().Err(err).Str("component", componentName).Msg("screencap failed")
		return nil, nil, false
	}
	img, err := ctrl.CacheImage()
	if err != nil || img == nil {
		log.Error().Err(err).Str("component", componentName).Msg("failed to read cached image")
		return nil, nil, false
	}

	rgba := minicv.ImageConvertRGBA(img)
	rect := image.Rect(mapCropX, mapCropY, mapCropX+mapCropW, mapCropY+mapCropH)
	return rgba, grayscale(minicv.ImageCropRect(rgba, rect)), true
}

// grabSettled 连拍直到画面静止。拖动带惯性，拍太早会拿到还在滑动的中间帧。
func grabSettled(ctrl *maa.Controller) (*image.RGBA, []uint8, bool) {
	var prevGray []uint8
	for range settleTries {
		time.Sleep(settlePollMs * time.Millisecond)
		rgba, gray, ok := grab(ctrl)
		if !ok {
			return nil, nil, false
		}
		if prevGray != nil && meanAbsDiff(prevGray, gray) < settleMaxDiff {
			return rgba, gray, true
		}
		prevGray = gray
	}
	// 还没停稳就用最后一帧
	rgba, gray, ok := grab(ctrl)
	if ok {
		log.Warn().Str("component", componentName).Msg("frame still moving after settle attempts, using the last one")
	}
	return rgba, gray, ok
}

// captureSettled 截第一屏并落盘。
func captureSettled(ctrl *maa.Controller, outDir string, index int) (shot, bool) {
	rgba, gray, ok := grabSettled(ctrl)
	if !ok {
		return shot{}, false
	}
	name := fmt.Sprintf("frame_%02d.png", index)
	if err := writePNG(filepath.Join(outDir, name), rgba); err != nil {
		log.Error().Err(err).Str("component", componentName).Msg("failed to save frame")
		return shot{}, false
	}
	return shot{file: name, gray: gray}, true
}

func meanAbsDiff(a, b []uint8) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return math.Inf(1)
	}
	var sum float64
	for i := range a {
		sum += math.Abs(float64(a[i]) - float64(b[i]))
	}
	return sum / float64(len(a))
}

func writePNG(path string, img image.Image) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := png.Encode(file, img); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

// probeShift 回答「这一屏到底动没动」，顺便给出位移。
//
// 模板只取**安全区正中**的一块，四周相对屏幕边缘避让 probeEdgePad，原因有三：
//   - 画面边缘全是固定 UI：标题带、右上角「O.M.V.帝江号」横幅、底部按钮。
//     它们在地图拖动时纹丝不动，一旦被选成模板，每屏都测出 ncc≈1.0、位移 (0,0)，
//     于是整轮扫描被误判成「到顶」而提前结束（2026-12-01 12:52 那轮只有 3 帧）。
//   - 地图内容集中在画面中央，中心那块最可能是真实地图而不是 UI 或纯黑边。
//   - 模板固定在正中，可测位移上限就是 (安全区边长 − 模板边长) / 2，能精确算出来。
//
// want 是本次拖动的内容方向（正 = 看更右/更下）。返回值满足：
// 上一屏的 (x, y) 在本屏出现在 (x+shift.X, y+shift.Y)。
func probeShift(prev, cur []uint8, want image.Point) (image.Point, float64, bool) {
	w, h := mapCropW, mapCropH
	if len(prev) != w*h || len(cur) != w*h {
		return image.Point{}, 0, false
	}

	var lastShift image.Point
	var lastScore float64
	tried := false
	for _, t := range probeSizes {
		// 这一档装不下本次位移就跳过，别指望它能测对
		if maxShiftX(t) < abs(want.X) || maxShiftY(t) < abs(want.Y) {
			continue
		}
		tried = true
		shift, score, ok := probeShiftAt(prev, cur, want, t)
		if ok {
			return shift, score, true
		}
		lastShift, lastScore = shift, score
	}
	if !tried {
		return image.Point{}, 0, false
	}
	return lastShift, lastScore, false
}

// probeSquare 给出「取模板的正方形」：以**画面正中**为中心，四边各避让
// probeEdgePad，边长取屏幕短边减去两侧避让，保证是个正方形。
//
// 为什么要避让而不是直接用整块屏幕：屏幕边缘紧贴固定 UI（标题带、
// 右上角「O.M.V.帝江号」横幅、底部按钮）。那些东西在地图拖动时纹丝不动，
// 一旦被选成模板，每屏都会测出 ncc≈1.0、位移 (0,0)，整轮扫描被误判成
// 「到顶」而提前结束（2026-12-01 12:52 那轮只有 3 帧）。
func probeSquare() (x0, y0, x1, y1 int) {
	side := min(screenW, screenH) - 2*probeEdgePad
	cx, cy := screenW/2, screenH/2
	return cx - side/2, cy - side/2, cx + side/2, cy + side/2
}

// probeOrigin 返回边长 t 的模板在**安全区灰度图**里的左上角：正方形正中。
//
// 不做「按方差挑位置」——那正是会把模板甩到右上角舰船横幅上的做法。
func probeOrigin(t int) (int, int, bool) {
	sx0, sy0, sx1, sy1 := probeSquare()
	if sx1-sx0 < t || sy1-sy0 < t {
		return 0, 0, false
	}
	// 正方形中心（屏幕坐标）→ 安全区坐标
	bx := (sx0+sx1)/2 - t/2 - mapCropX
	by := (sy0+sy1)/2 - t/2 - mapCropY
	if bx < 0 || by < 0 || bx+t > mapCropW || by+t > mapCropH {
		return 0, 0, false
	}
	return bx, by, true
}

// maxShiftX 返回边长 t 的模板居中时，横向能测到的最大位移。
//
// 模板固定在画面正中，内容移动 s 后模板落点仍要在安全区灰度图内，所以
// |s| <= min(到左边距, 到右边距)。这是硬约束。
func maxShiftX(t int) int {
	bx, _, ok := probeOrigin(t)
	if !ok {
		return 0
	}
	return min(bx, mapCropW-bx-t)
}

// maxShiftY 同 maxShiftX，纵向。
func maxShiftY(t int) int {
	_, by, ok := probeOrigin(t)
	if !ok {
		return 0
	}
	return min(by, mapCropH-by-t)
}

// probeShiftAt 用边长 t 的模板测一次位移。模板固定取画面正中。
func probeShiftAt(prev, cur []uint8, want image.Point, t int) (image.Point, float64, bool) {
	w, h := mapCropW, mapCropH

	bx, by, ok := probeOrigin(t)
	if !ok {
		return image.Point{}, 0, false
	}

	if blockVariance(prev, w, bx, by, t) < probeMinVariance {
		return image.Point{}, 0, false
	}

	tpl := cropBlock(prev, w, bx, by, t)

	// 搜索范围：模板在上一屏的正中，内容朝 -want 方向移动，幅度不超过可测上限。
	// 方向可信、幅度不可信（实测指令 560 只走 164~352），所以只搜「朝期望方向」
	// 的那半边，既排除反方向的假峰，又容得下实测与指令的偏差。
	mx, my := maxShiftX(t), maxShiftY(t)
	rx0, rx1 := bx-mx, bx+mx
	ry0, ry1 := by-my, by+my
	if want.X > 0 {
		rx1 = bx
	} else if want.X < 0 {
		rx0 = bx
	}
	if want.Y > 0 {
		ry1 = by
	} else if want.Y < 0 {
		ry0 = by
	}
	rx0, rx1 = clampInt(rx0, 0, w-t), clampInt(rx1, 0, w-t)
	ry0, ry1 = clampInt(ry0, 0, h-t), clampInt(ry1, 0, h-t)

	// 一级：降采样粗搜
	ds := probeCoarse
	dw, dh := w/ds, h/ds
	dt := t / ds
	if dt < 4 {
		return image.Point{}, 0, false
	}
	dCur := downsample(cur, w, h, ds)
	dTpl := cropBlock(downsample(prev, w, h, ds), dw, bx/ds, by/ds, dt)

	bestCoarse := math.Inf(-1)
	cx, cy := rx0/ds, ry0/ds
	for y := max(0, ry0/ds); y <= min(dh-dt, ry1/ds); y++ {
		for x := max(0, rx0/ds); x <= min(dw-dt, rx1/ds); x++ {
			if s := blockNCC(dCur, dw, x, y, dTpl, dt); s > bestCoarse {
				bestCoarse, cx, cy = s, x, y
			}
		}
	}

	// 二级：全分辨率，在粗搜结果附近精修
	fx, fy := cx*ds, cy*ds
	bestFine := math.Inf(-1)
	rx, ry := fx, fy
	for y := max(ry0, fy-ds); y <= min(ry1, fy+ds); y++ {
		for x := max(rx0, fx-ds); x <= min(rx1, fx+ds); x++ {
			if s := blockNCC(cur, w, x, y, tpl, t); s > bestFine {
				bestFine, rx, ry = s, x, y
			}
		}
	}

	shift := image.Point{X: rx - bx, Y: ry - by}
	if bestFine < minProbeNCC {
		return shift, bestFine, false
	}
	return shift, bestFine, true
}

// blockNCC 计算 img 中 (ix, iy) 处的 t×t 块与 tpl 的零均值归一化相关。
func blockNCC(img []uint8, w, ix, iy int, tpl []uint8, t int) float64 {
	var sa, sb, saa, sbb, sab float64
	for y := 0; y < t; y++ {
		row := (iy + y) * w
		trow := y * t
		for x := 0; x < t; x++ {
			a := float64(img[row+ix+x])
			b := float64(tpl[trow+x])
			sa += a
			sb += b
			saa += a * a
			sbb += b * b
			sab += a * b
		}
	}
	n := float64(t * t)
	cov := sab - sa*sb/n
	va := saa - sa*sa/n
	vb := sbb - sb*sb/n
	den := math.Sqrt(va * vb)
	if den < 1e-9 {
		return math.Inf(-1)
	}
	return cov / den
}

// blockVariance 返回 img 中 (x, y) 处 t×t 块的方差，用来判断这块够不够有纹理。
func blockVariance(img []uint8, w, x, y, t int) float64 {
	var s, s2 float64
	for yy := 0; yy < t; yy++ {
		row := (y+yy)*w + x
		for xx := 0; xx < t; xx++ {
			v := float64(img[row+xx])
			s += v
			s2 += v * v
		}
	}
	n := float64(t * t)
	mean := s / n
	return s2/n - mean*mean
}

// cropBlock 从灰度图里拷出一块 t×t。
func cropBlock(img []uint8, w, x, y, t int) []uint8 {
	out := make([]uint8, 0, t*t)
	for yy := 0; yy < t; yy++ {
		row := (y+yy)*w + x
		out = append(out, img[row:row+t]...)
	}
	return out
}

// clampPair 保持 (a, b) 的间距，把两端一起平移到 [lo, hi] 之内。
// 用于把拖动线段整体挪回安全区，而不缩短行程。
func clampPair(a, b, lo, hi int) (int, int) {
	span := b - a
	length := abs(span)
	if length > hi-lo {
		// 行程本身就超过可用范围，只能压缩
		a, b = lo, hi
		return a, b
	}
	loEnd, hiEnd := min(a, b), max(a, b)
	if loEnd < lo {
		shift := lo - loEnd
		return a + shift, b + shift
	}
	if hiEnd > hi {
		shift := hiEnd - hi
		return a - shift, b - shift
	}
	return a, b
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

func grayscale(img *image.RGBA) []uint8 {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	out := make([]uint8, 0, w*h)
	for y := range h {
		off := y * img.Stride
		for range w {
			r, g, b := img.Pix[off], img.Pix[off+1], img.Pix[off+2]
			out = append(out, uint8((299*uint32(r)+587*uint32(g)+114*uint32(b))/1000))
			off += 4
		}
	}
	return out
}

func downsample(src []uint8, w, h, factor int) []uint8 {
	nw, nh := w/factor, h/factor
	out := make([]uint8, 0, nw*nh)
	area := uint32(factor * factor)
	for y := range nh {
		for x := range nw {
			var sum uint32
			for dy := range factor {
				row := (y*factor + dy) * w
				for dx := range factor {
					sum += uint32(src[row+x*factor+dx])
				}
			}
			out = append(out, uint8(sum/area))
		}
	}
	return out
}

// manifest 交给 PC 拼接：每屏的文件名、相对第一屏的位移，以及拼接需要知道的几何。
type manifest struct {
	Component string      `json:"component"`
	Captured  string      `json:"captured_at"`
	Geometry  geometry    `json:"geometry"`
	Frames    []frameInfo `json:"frames"`
}

type geometry struct {
	FrameWidth  int `json:"frame_width"`
	FrameHeight int `json:"frame_height"`
	MapCropX    int `json:"map_crop_x"`
	MapCropY    int `json:"map_crop_y"`
	MapCropW    int `json:"map_crop_w"`
	MapCropH    int `json:"map_crop_h"`
}

type frameInfo struct {
	File string `json:"file"`
	X    int    `json:"x"`
	Y    int    `json:"y"`
}

func writeManifest(outDir string, shots []shot) error {
	data := manifest{
		Component: componentName,
		Captured:  time.Now().Format(time.RFC3339),
		Geometry: geometry{
			FrameWidth:  1280,
			FrameHeight: 720,
			MapCropX:    mapCropX,
			MapCropY:    mapCropY,
			MapCropW:    mapCropW,
			MapCropH:    mapCropH,
		},
		Frames: make([]frameInfo, 0, len(shots)),
	}
	for _, s := range shots {
		data.Frames = append(data.Frames, frameInfo{File: s.file, X: s.ox, Y: s.oy})
	}
	body, err := json.MarshalIndent(data, "", "    ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filepath.Join(outDir, "manifest.json"), body, 0o644)
}
