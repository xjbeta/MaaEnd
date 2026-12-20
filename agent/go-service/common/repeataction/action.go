package repeataction

import (
	"encoding/json"
	"time"

	maa "github.com/MaaXYZ/maa-framework-go/v4"
	"github.com/rs/zerolog/log"
)

const (
	defaultRepeatCount = 3
	defaultIntervalMs  = 3000
	// pollIntervalMs is the recognition cadence inside each interval_ms wait window.
	pollIntervalMs   = 500
	innerActionEntry = "__RepeatUntilActionInner"
)

type repeatUntilFoundParam struct {
	// Action is a built-in action type (e.g. "Click"). Mutually exclusive
	// with CustomAction; exactly one of them must be provided.
	Action string `json:"action"`
	// ActionParam is forwarded to the built-in action as its param, so the
	// repeated action keeps the same target/offset as the node it replaces.
	ActionParam json.RawMessage `json:"action_param,omitempty"`
	// CustomAction repeats a registered custom action (e.g. "AutoAltClickAction").
	CustomAction string `json:"custom_action,omitempty"`
	// CustomActionParam is forwarded to the custom action as-is.
	CustomActionParam json.RawMessage `json:"custom_action_param,omitempty"`
	WaitNodes         []string        `json:"wait_nodes"`
	RepeatCount       int             `json:"repeat_count,omitempty"`
	IntervalMs        int64           `json:"interval_ms,omitempty"`
	// RefreshCurrentRecognition re-runs the current node's recognition before the
	// first poll, so wait nodes that reference this node's box (as a PreTask roi)
	// resolve to the current frame instead of a cached one. Omit or true keeps the
	// previous behavior; false is for nodes with expensive recognition (e.g.
	// MapFind) whose wait nodes do not reference this node.
	RefreshCurrentRecognition *bool `json:"refresh_current_recognition,omitempty"`
}

// repeatOptions carries the per-call knobs of runRepeatUntil.
type repeatOptions struct {
	repeatCount int
	intervalMs  int64
	// untilFound selects the success condition: true means any wait node hitting,
	// false means the single wait node missing.
	untilFound bool
	// skipSeed skips the pre-poll refresh of the current node's recognition.
	skipSeed bool
}

type repeatUntilNotFoundParam struct {
	Action            string          `json:"action"`
	ActionParam       json.RawMessage `json:"action_param,omitempty"`
	CustomAction      string          `json:"custom_action,omitempty"`
	CustomActionParam json.RawMessage `json:"custom_action_param,omitempty"`
	WaitNode          string          `json:"wait_node"`
	RepeatCount       int             `json:"repeat_count,omitempty"`
	IntervalMs        int64           `json:"interval_ms,omitempty"`
}

// RepeatUntilFoundAction repeats a built-in or custom action until any wait node hits.
type RepeatUntilFoundAction struct{}

var _ maa.CustomActionRunner = &RepeatUntilFoundAction{}

func (a *RepeatUntilFoundAction) Run(ctx *maa.Context, arg *maa.CustomActionArg) bool {
	var p repeatUntilFoundParam
	if err := json.Unmarshal([]byte(arg.CustomActionParam), &p); err != nil {
		log.Error().Err(err).Str("component", "RepeatUntilFoundAction").Msg("failed to parse params")
		return false
	}
	actionNode, ok := buildActionNode(p.Action, p.ActionParam, p.CustomAction, p.CustomActionParam)
	if !ok {
		log.Error().Str("component", "RepeatUntilFoundAction").Msg("either action or custom_action is required")
		return false
	}
	return runRepeatUntil(ctx, arg, "RepeatUntilFoundAction", actionNode, p.WaitNodes, repeatOptions{
		repeatCount: p.RepeatCount,
		intervalMs:  p.IntervalMs,
		untilFound:  true,
		skipSeed:    p.RefreshCurrentRecognition != nil && !*p.RefreshCurrentRecognition,
	})
}

// RepeatUntilNotFoundAction repeats a built-in or custom action until the wait node misses.
type RepeatUntilNotFoundAction struct{}

var _ maa.CustomActionRunner = &RepeatUntilNotFoundAction{}

func (a *RepeatUntilNotFoundAction) Run(ctx *maa.Context, arg *maa.CustomActionArg) bool {
	var p repeatUntilNotFoundParam
	if err := json.Unmarshal([]byte(arg.CustomActionParam), &p); err != nil {
		log.Error().Err(err).Str("component", "RepeatUntilNotFoundAction").Msg("failed to parse params")
		return false
	}
	var waitNodes []string
	if p.WaitNode != "" {
		waitNodes = []string{p.WaitNode}
	}
	actionNode, ok := buildActionNode(p.Action, p.ActionParam, p.CustomAction, p.CustomActionParam)
	if !ok {
		log.Error().Str("component", "RepeatUntilNotFoundAction").Msg("either action or custom_action is required")
		return false
	}
	return runRepeatUntil(ctx, arg, "RepeatUntilNotFoundAction", actionNode, waitNodes, repeatOptions{
		repeatCount: p.RepeatCount,
		intervalMs:  p.IntervalMs,
	})
}

// buildActionNode constructs the v2 action override for the inner node. When
// customAction is set, it wraps the custom action (and its param); otherwise it
// falls back to the built-in action type, forwarding actionParam when given.
// Returns false when neither action nor customAction is given.
func buildActionNode(action string, actionParam json.RawMessage, customAction string, customActionParam json.RawMessage) (map[string]any, bool) {
	if customAction != "" {
		param := map[string]any{"custom_action": customAction}
		if len(customActionParam) > 0 {
			var v any
			if err := json.Unmarshal(customActionParam, &v); err != nil {
				log.Warn().Err(err).Str("custom_action", customAction).Msg("invalid custom_action_param, forwarding empty param")
			} else {
				param["custom_action_param"] = v
			}
		}
		return map[string]any{"type": "Custom", "param": param}, true
	}
	if action != "" {
		param := map[string]any{}
		// 内置动作的参数（例如 Click 的 target_offset）必须跟着一起转发，
		// 否则重试点击会退回识别框中心，可能点到相邻目标。
		if len(actionParam) > 0 {
			var v map[string]any
			if err := json.Unmarshal(actionParam, &v); err != nil {
				log.Warn().Err(err).Str("action", action).Msg("invalid action_param, repeating the action without param")
			} else if v != nil {
				param = v
			}
		}
		return map[string]any{"type": action, "param": param}, true
	}
	return nil, false
}

func runRepeatUntil(
	ctx *maa.Context,
	arg *maa.CustomActionArg,
	component string,
	actionNode map[string]any,
	waitNodes []string,
	opts repeatOptions,
) bool {
	if len(waitNodes) == 0 || opts.intervalMs < 0 {
		log.Error().
			Str("component", component).
			Int("wait_nodes", len(waitNodes)).
			Int64("interval_ms", opts.intervalMs).
			Msg("invalid params")
		return false
	}

	if opts.repeatCount <= 0 {
		opts.repeatCount = defaultRepeatCount
	}
	if opts.intervalMs == 0 {
		opts.intervalMs = defaultIntervalMs
	}

	ctrl := ctx.GetTasker().GetController()
	poll := time.Duration(pollIntervalMs) * time.Millisecond

	for i := 0; i < opts.repeatCount; i++ {
		if ctx.GetTasker().Stopping() {
			return false
		}

		if _, err := ctx.RunAction(innerActionEntry, arg.Box, "", map[string]any{
			innerActionEntry: map[string]any{
				// 临时节点只执行一次动作，显式清零 Framework 的节点级默认等待，
				// 使 intervalMs 成为动作完成后、轮询识别前唯一的主动等待窗口。
				"pre_delay":  0,
				"post_delay": 0,
				"rate_limit": 0,
				"action":     actionNode,
			},
		}); err != nil {
			log.Warn().Err(err).Str("component", component).Int("attempt", i+1).Msg("inner action failed")
		}

		// Within intervalMs, poll recognition every pollIntervalMs so a fast UI
		// transition can succeed without waiting out the full window.
		deadline := time.Now().Add(time.Duration(opts.intervalMs) * time.Millisecond)
		// wait node 可能以本节点为 roi（PreTask 引用）。当前节点的识别结果要等
		// 动作返回后才写入运行时缓存，这里在等待窗口的首帧刷新一次，让引用
		// 解析到当前画面，而不是上一次运行留下的识别框。识别代价高的节点
		// （如 MapFind）可显式关闭这次刷新。
		seedPending := !opts.skipSeed && arg.CurrentTaskName != ""
		for {
			if ctx.GetTasker().Stopping() {
				return false
			}

			remaining := time.Until(deadline)
			if remaining <= 0 {
				break
			}

			sleep := poll
			if sleep > remaining {
				sleep = remaining
			}
			time.Sleep(sleep)

			if ctx.GetTasker().Stopping() {
				return false
			}

			if job, err := ctrl.PostScreencap(); err == nil {
				job.Wait()
			}
			img, err := ctrl.CacheImage()
			if err != nil || img == nil {
				log.Warn().Err(err).Str("component", component).Msg("cache image failed")
				continue
			}

			if seedPending {
				seedPending = false
				if _, err := ctx.RunRecognition(arg.CurrentTaskName, img); err != nil {
					log.Warn().Err(err).Str("component", component).Str("node", arg.CurrentTaskName).Msg("refresh current node failed")
				}
			}

			if opts.untilFound {
				for _, node := range waitNodes {
					if detail, err := ctx.RunRecognition(node, img); err == nil && detail != nil && detail.Hit {
						return true
					}
				}
			} else {
				detail, err := ctx.RunRecognition(waitNodes[0], img)
				if err != nil || detail == nil || !detail.Hit {
					return true
				}
			}
		}
	}
	return false
}
