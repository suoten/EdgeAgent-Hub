package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edgelite/edgeagent-hub/internal/agent"
	"github.com/edgelite/edgeagent-hub/internal/messaging"
	"github.com/edgelite/edgeagent-hub/internal/models"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/sirupsen/logrus"
	"gopkg.in/yaml.v3"
)

// Engine 是编排 DSL 引擎，负责解析和执行 YAML 工作流
type Engine struct {
	registry      *agent.Registry
	bridge        *messaging.Bridge
	jsManager     *messaging.JetStreamManager // JetStream 持久化管理器（可选）
	logger        *logrus.Entry
	workflowDir   string
	maxConcurrent int
	defaultTimeout time.Duration

	// 已加载的工作流
	workflows     map[string]*models.Workflow
	mu            sync.RWMutex

	// 活跃执行
	executions    sync.Map // workflowID → *models.WorkflowExecution
	// 执行历史上限（防止长期运行内存无上限增长）
	maxExecutions int

	// 模板渲染器
	templateRe    *regexp.Regexp

	// 自动触发冷却（workflowName → 上次触发时间），防止告警风暴
	triggerCooldowns sync.Map
	// 冷却间隔
	triggerCooldown time.Duration
}

// NewEngine 创建编排引擎
func NewEngine(registry *agent.Registry, bridge *messaging.Bridge, workflowDir string,
	maxConcurrent int, defaultTimeout time.Duration, logger *logrus.Entry) *Engine {
	return &Engine{
		registry:        registry,
		bridge:          bridge,
		logger:          logger,
		workflowDir:     workflowDir,
		maxConcurrent:   maxConcurrent,
		defaultTimeout:  defaultTimeout,
		workflows:       make(map[string]*models.Workflow),
		templateRe:      regexp.MustCompile(`\{\{\s*([^}]+?)\s*\}\}`),
		maxExecutions:   200,
		triggerCooldown: 60 * time.Second,
	}
}

// SetJetStreamManager 设置 JetStream 持久化管理器（启用断点续行）
func (e *Engine) SetJetStreamManager(jsm *messaging.JetStreamManager) {
	e.jsManager = jsm
}

// RecoverExecutions 从 JetStream 恢复未完成的编排执行（断点续行）
func (e *Engine) RecoverExecutions() {
	if e.jsManager == nil {
		e.logger.Warn("JetStream manager not set, skipping execution recovery")
		return
	}

	e.logger.Info("Recovering incomplete workflow executions from JetStream...")
	err := e.jsManager.RecoverExecutions(func(exec *models.WorkflowExecution) {
		wf, ok := e.GetWorkflow(exec.WorkflowName)
		if !ok {
			e.logger.Warnf("Cannot recover execution %s: workflow %s not found", exec.WorkflowID, exec.WorkflowName)
			return
		}

		e.logger.Infof("Resuming execution %s (workflow: %s, completed steps: %d)",
			exec.WorkflowID, exec.WorkflowName, len(exec.Steps))

		// 恢复执行：从上次断点继续
		go e.executeRecovered(exec, wf)
	})
	if err != nil {
		e.logger.Errorf("Failed to recover executions: %v", err)
	}
}

// executeRecovered 恢复执行已持久化的编排
func (e *Engine) executeRecovered(execution *models.WorkflowExecution, wf *models.Workflow) {
	// 找到上次执行到哪一步
	completedSteps := make(map[string]bool)
	for stepID, result := range execution.Steps {
		if result.Status == "completed" {
			completedSteps[stepID] = true
		}
	}

	// 构建上下文，恢复步骤输出
	ctx := &WorkflowContext{
		Execution:   execution,
		TriggerData: execution.TriggerData,
		StepOutputs: make(map[string]any),
	}

	// 执行剩余步骤
	for _, step := range wf.Steps {
		if completedSteps[step.ID] {
			continue // 跳过已完成的步骤
		}

		// 检查条件
		if step.Condition != "" {
			result, err := e.evaluateCondition(step.Condition, ctx)
			if err != nil || !result {
				ctx.setStepResult(step.ID, models.StepResult{
					ID: step.ID, Status: "skipped", StartTime: time.Now(),
				})
				continue
			}
		}

		stepCopy := step
		e.executeStep(ctx, &stepCopy)

		// 每步执行后持久化状态到 JetStream
		if e.jsManager != nil {
			if err := e.jsManager.PublishExecutionState(execution); err != nil {
				e.logger.Warnf("Failed to persist execution state: %v", err)
			}
		}
	}

	// 判断最终状态
	hasFailed := false
	ctx.stepsMu.Lock()
	for _, stepResult := range execution.Steps {
		if stepResult.Status == "failed" {
			hasFailed = true
			break
		}
	}
	ctx.stepsMu.Unlock()
	if hasFailed {
		execution.Status = "failed"
	} else {
		execution.Status = "completed"
	}
	now := time.Now()
	execution.EndTime = &now
	e.executions.Store(execution.WorkflowID, execution)

	// 持久化最终状态
	if e.jsManager != nil {
		e.jsManager.PublishExecutionState(execution)
	}

	e.logger.Infof("Recovered execution %s completed (status: %s)", execution.WorkflowID, execution.Status)
}

// LoadWorkflows 从目录加载所有 YAML 工作流
func (e *Engine) LoadWorkflows() error {
	entries, err := os.ReadDir(e.workflowDir)
	if err != nil {
		return fmt.Errorf("failed to read workflow directory %s: %w", e.workflowDir, err)
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if ext != ".yaml" && ext != ".yml" {
			continue
		}

		path := filepath.Join(e.workflowDir, entry.Name())
		if err := e.loadWorkflowFile(path); err != nil {
			e.logger.Errorf("Failed to load workflow %s: %v", path, err)
		}
	}

	e.logger.Infof("Loaded %d workflows from %s", len(e.workflows), e.workflowDir)
	return nil
}

// loadWorkflowFile 加载单个工作流文件
func (e *Engine) loadWorkflowFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("failed to read file: %w", err)
	}

	var wf models.Workflow
	if err := yaml.Unmarshal(data, &wf); err != nil {
		return fmt.Errorf("failed to parse YAML: %w", err)
	}

	if wf.Name == "" {
		wf.Name = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}

	e.workflows[wf.Name] = &wf
	e.logger.Infof("Loaded workflow: %s (%d steps, trigger: %s/%s)",
		wf.Name, len(wf.Steps), wf.Trigger.Source, wf.Trigger.Topic)
	return nil
}

// AddWorkflow 添加一个工作流定义
func (e *Engine) AddWorkflow(wf *models.Workflow) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.workflows[wf.Name] = wf
	e.logger.Infof("Added workflow: %s (%d steps)", wf.Name, len(wf.Steps))
}

// RemoveWorkflow 移除一个工作流
func (e *Engine) RemoveWorkflow(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.workflows, name)
}

// ListWorkflows 列出所有工作流
func (e *Engine) ListWorkflows() []*models.Workflow {
	e.mu.RLock()
	defer e.mu.RUnlock()

	result := make([]*models.Workflow, 0, len(e.workflows))
	for _, wf := range e.workflows {
		result = append(result, wf)
	}
	return result
}

// GetWorkflow 获取指定工作流
func (e *Engine) GetWorkflow(name string) (*models.Workflow, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	wf, ok := e.workflows[name]
	return wf, ok
}

// Trigger 手动触发工作流
func (e *Engine) Trigger(workflowName string, triggerData map[string]any) (*models.WorkflowExecution, error) {
	wf, ok := e.GetWorkflow(workflowName)
	if !ok {
		return nil, fmt.Errorf("workflow not found: %s", workflowName)
	}

	execution := &models.WorkflowExecution{
		WorkflowID:   fmt.Sprintf("wf-%s-%s", time.Now().Format("20060102-150405"), uuid.New().String()[:8]),
		WorkflowName: workflowName,
		Status:       "running",
		StartTime:    time.Now(),
		Steps:        make(map[string]models.StepResult),
		TriggerData:  triggerData,
	}

	e.executions.Store(execution.WorkflowID, execution)

	// 持久化初始状态到 JetStream
	if e.jsManager != nil {
		if err := e.jsManager.PublishExecutionState(execution); err != nil {
			e.logger.Warnf("Failed to persist initial execution state: %v", err)
		}
	}

	// 异步执行
	go e.execute(execution, wf)

	return execution, nil
}

// execute 执行工作流
func (e *Engine) execute(execution *models.WorkflowExecution, wf *models.Workflow) {
	defer func() {
		now := time.Now()
		execution.EndTime = &now
		e.executions.Store(execution.WorkflowID, execution)
		e.trimExecutions()
	}()

	e.logger.Infof("Workflow execution started: %s (workflow: %s)", execution.WorkflowID, wf.Name)

	// 构建上下文
	ctx := &WorkflowContext{
		Execution:   execution,
		TriggerData: execution.TriggerData,
		StepOutputs: make(map[string]any),
	}

	// 执行步骤（下标循环以便跳过已并行执行的步骤）
	for i := 0; i < len(wf.Steps); i++ {
		// 检查是否已被 on_failure=abort 中止
		if ctx.isAborted() {
			e.logger.Warnf("Workflow %s aborted, skipping remaining steps", execution.WorkflowID)
			break
		}

		step := &wf.Steps[i]

		// 检查条件
		if step.Condition != "" {
			result, err := e.evaluateCondition(step.Condition, ctx)
			if err != nil {
				e.logger.Warnf("Workflow %s step %s condition error: %v, skipping", execution.WorkflowID, step.ID, err)
				ctx.setStepResult(step.ID, models.StepResult{
					ID: step.ID, Status: "skipped", Error: err.Error(),
					StartTime: time.Now(),
				})
				continue
			}
			if !result {
				e.logger.Infof("Workflow %s step %s condition not met, skipping", execution.WorkflowID, step.ID)
				ctx.setStepResult(step.ID, models.StepResult{
					ID: step.ID, Status: "skipped",
					StartTime: time.Now(),
				})
				continue
			}
		}

		// 处理并行步骤：收集连续的并行步骤并一次性执行
		if step.Parallel && i < len(wf.Steps)-1 {
			var parallelSteps []models.StepDef
			parallelSteps = append(parallelSteps, *step)
			endIdx := i
			for j := i + 1; j < len(wf.Steps); j++ {
				if wf.Steps[j].Parallel {
					parallelSteps = append(parallelSteps, wf.Steps[j])
					endIdx = j
				} else {
					break
				}
			}
			e.executeParallel(ctx, parallelSteps)
			// 关键修复：跳过已并行执行的步骤（BUG-01：原来 continue 后下一轮会重复执行）
			i = endIdx
			continue
		}

		// 串行执行
		e.executeStep(ctx, step)

		// on_failure=abort 时立即中止后续步骤（BUG-02）
		if ctx.isAborted() {
			e.logger.Warnf("Workflow %s aborted after step %s failure", execution.WorkflowID, step.ID)
			break
		}

		// 每步执行后持久化状态到 JetStream（断点续行）
		if e.jsManager != nil {
			if err := e.jsManager.PublishExecutionState(execution); err != nil {
				e.logger.Warnf("Failed to persist execution state after step %s: %v", step.ID, err)
			}
		}
	}

	// 判断最终状态
	hasFailed := false
	ctx.stepsMu.Lock()
	for _, stepResult := range execution.Steps {
		if stepResult.Status == "failed" {
			hasFailed = true
			break
		}
	}
	ctx.stepsMu.Unlock()
	if hasFailed {
		execution.Status = "failed"
	} else {
		execution.Status = "completed"
	}

	e.logger.Infof("Workflow execution completed: %s (status: %s)", execution.WorkflowID, execution.Status)

	// 持久化最终状态到 JetStream
	if e.jsManager != nil {
		if err := e.jsManager.PublishExecutionState(execution); err != nil {
			e.logger.Warnf("Failed to persist final execution state: %v", err)
		}
	}
}

// setStepOutput 安全写入步骤输出
func (ctx *WorkflowContext) setStepOutput(key string, value any) {
	ctx.stepMu.Lock()
	defer ctx.stepMu.Unlock()
	ctx.StepOutputs[key] = value
}

// getStepOutput 安全读取步骤输出
func (ctx *WorkflowContext) getStepOutput(key string) (any, bool) {
	ctx.stepMu.RLock()
	defer ctx.stepMu.RUnlock()
	val, ok := ctx.StepOutputs[key]
	return val, ok
}

// setStepResult 安全写入步骤结果
func (ctx *WorkflowContext) setStepResult(stepID string, result models.StepResult) {
	ctx.stepsMu.Lock()
	defer ctx.stepsMu.Unlock()
	ctx.Execution.Steps[stepID] = result
}

// executeStep 执行单个步骤
func (e *Engine) executeStep(ctx *WorkflowContext, step *models.StepDef) {
	startTime := time.Now()
	result := models.StepResult{
		ID:        step.ID,
		Status:    "running",
		StartTime: startTime,
	}
	ctx.setStepResult(step.ID, result)

	// 解析超时
	timeout := e.defaultTimeout
	if step.Timeout != "" {
		if d, err := time.ParseDuration(step.Timeout); err == nil {
			timeout = d
		}
	}

	// 渲染输入
	renderedInput := e.renderTemplate(step.Input, ctx)

	// 创建带超时的 context
	stepCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// 调用智能体
	output, err := e.callAgent(stepCtx, step.Agent, renderedInput)

	now := time.Now()
	result.EndTime = &now
	result.DurationMS = float64(now.Sub(startTime).Microseconds()) / 1000.0

	if err != nil {
		e.logger.Errorf("Workflow %s step %s failed: %v", ctx.Execution.WorkflowID, step.ID, err)
		result.Status = "failed"
		result.Error = err.Error()

		// 处理失败策略
		e.handleFailure(ctx, step, err)
	} else {
		result.Status = "completed"
		result.Output = output
		ctx.setStepOutput(step.ID, output)
		if step.Output != "" {
			ctx.setStepOutput(step.Output, output)
		}
		e.logger.Infof("Workflow %s step %s completed (%.2fms)", ctx.Execution.WorkflowID, step.ID, result.DurationMS)
	}

	ctx.setStepResult(step.ID, result)
}

// executeParallel 并行执行多个步骤
func (e *Engine) executeParallel(ctx *WorkflowContext, steps []models.StepDef) {
	var wg sync.WaitGroup
	for _, step := range steps {
		wg.Add(1)
		go func(s models.StepDef) {
			defer wg.Done()
			e.executeStep(ctx, &s)
		}(step)
	}
	wg.Wait()
}

// callAgent 调用智能体执行推理
func (e *Engine) callAgent(ctx context.Context, agentID string, input any) (any, error) {
	// 通过 NATS 发送请求（内置智能体有 NATS 订阅处理器，即使 registry 中状态为 offline 也能响应）
	inputBytes, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal input: %w", err)
	}

	// 关键修复 (BUG-09)：按步骤上下文的截止时间计算 NATS 请求超时，
	// 不再硬编码 5 秒（避免 LLM 等 30 秒步骤被错误超时切断）
	timeout := 5 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > 0 {
			timeout = remaining
		}
	}

	subject := fmt.Sprintf("agent.%s.invoke", agentID)
	msg, err := e.bridge.RequestNATS(subject, inputBytes, timeout)
	if err != nil {
		// ONNX 推理智能体离线时返回友好指引（Sidecar 由 Python 独占订阅该主题）
		if agentID == "onnx.inference" {
			return nil, fmt.Errorf("ONNX sidecar 不可用 (agent onnx.inference 无响应)。请启动 AI Sidecar: python ai_sidecar/inference_onnx.py --nats-url nats://127.0.0.1:4222")
		}
		return nil, fmt.Errorf("agent %s invoke failed: %w", agentID, err)
	}

	var output any
	if err := json.Unmarshal(msg.Data, &output); err != nil {
		// 尝试作为原始字符串
		return string(msg.Data), nil
	}
	return output, nil
}

// handleFailure 处理步骤失败
func (e *Engine) handleFailure(ctx *WorkflowContext, step *models.StepDef, err error) {
	if step.OnFailure == nil {
		return
	}

	switch v := step.OnFailure.(type) {
	case string:
		switch v {
		case "continue":
			e.logger.Infof("Step %s on_failure=continue, proceeding", step.ID)
		case "abort":
			e.logger.Errorf("Step %s on_failure=abort, stopping workflow", step.ID)
			ctx.Execution.Status = "failed"
			ctx.Execution.Error = fmt.Sprintf("step %s aborted: %v", step.ID, err)
			// 关键修复 (BUG-02)：标记中止信号，主循环检测后立即停止执行后续步骤
			ctx.abort()
		}
	case map[string]any:
		// {agent: "template.fallback_alert"} → 调用回退智能体
		if fallbackAgent, ok := v["agent"].(string); ok {
			e.logger.Infof("Step %s on_failure=fallback, calling %s", step.ID, fallbackAgent)
			fallbackInput := map[string]any{
				"failed_step": step.ID,
				"error":       err.Error(),
				"trigger":     ctx.TriggerData,
			}
			output, fallbackErr := e.callAgent(context.Background(), fallbackAgent, fallbackInput)
			if fallbackErr != nil {
				e.logger.Errorf("Fallback agent %s also failed: %v", fallbackAgent, fallbackErr)
			} else {
				ctx.setStepOutput(step.ID+"_fallback", output)
			}
		}
	}
}

// evaluateCondition 评估条件表达式
// 支持简单的表达式如: "anomaly_result.confidence > 0.9"
// "alert_message.urgency >= HIGH"
// "status == \"critical\"" (字符串相等)
// "a > 1 AND b < 5 OR c != 0" (AND 优先于 OR)
func (e *Engine) evaluateCondition(condition string, ctx *WorkflowContext) (bool, error) {
	// 渲染模板变量
	rendered := e.renderString(condition, ctx)

	// 关键修复 (BUG-03)：先按 OR 分割（OR 优先级最低），再按 AND 分割，
	// 分割时保留原始大小写（不破坏变量名/字符串比较的大小写敏感性）
	orRe := regexp.MustCompile(`(?i)\s+OR\s+`)
	andRe := regexp.MustCompile(`(?i)\s+AND\s+`)

	if orRe.MatchString(rendered) {
		parts := orRe.Split(rendered, -1)
		for _, part := range parts {
			r, err := e.evaluateCondition(strings.TrimSpace(part), ctx)
			if err == nil && r {
				return true, nil
			}
		}
		// 任一 OR 分支为真已返回；全为假或出错则返回最后一个错误/假
		r, err := e.evaluateCondition(strings.TrimSpace(parts[len(parts)-1]), ctx)
		return r, err
	}

	if andRe.MatchString(rendered) {
		parts := andRe.Split(rendered, -1)
		for _, part := range parts {
			r, err := e.evaluateCondition(strings.TrimSpace(part), ctx)
			if err != nil {
				return false, err
			}
			if !r {
				return false, nil
			}
		}
		return true, nil
	}

	// 单个比较: field operator value
	operators := []string{">=", "<=", "!=", "==", ">", "<"}
	for _, op := range operators {
		if idx := strings.Index(rendered, op); idx > 0 {
			left := strings.TrimSpace(rendered[:idx])
			right := strings.TrimSpace(rendered[idx+len(op):])

			leftVal := e.resolveValue(left, ctx)
			rightVal := e.resolveValue(right, ctx)

			return e.compareValues(leftVal, op, rightVal)
		}
	}

	// 简单布尔值
	switch strings.ToLower(rendered) {
	case "true", "1":
		return true, nil
	case "false", "0":
		return false, nil
	}

	return false, fmt.Errorf("unable to evaluate condition: %s", condition)
}

// resolveValue 解析值
func (e *Engine) resolveValue(expr string, ctx *WorkflowContext) any {
	expr = strings.TrimSpace(expr)

	// 引用字符串
	if (strings.HasPrefix(expr, "\"") && strings.HasSuffix(expr, "\"")) ||
		(strings.HasPrefix(expr, "'") && strings.HasSuffix(expr, "'")) {
		return expr[1 : len(expr)-1]
	}

	// 数字
	if f, err := strconv.ParseFloat(expr, 64); err == nil {
		return f
	}

	// 枚举值
	switch strings.ToUpper(expr) {
	case "HIGH":
		return float64(3)
	case "MEDIUM":
		return float64(2)
	case "LOW":
		return float64(1)
	case "CRITICAL":
		return float64(4)
	}

	// 从步骤输出解析字段
	parts := strings.Split(expr, ".")
	if len(parts) >= 2 {
		stepName := parts[0]
		fieldPath := parts[1:]

		val, ok := ctx.getStepOutput(stepName)
		if !ok {
			return nil
		}
		result := e.navigateMap(val, fieldPath)
		// 枚举字符串映射为数值，支持 urgency >= HIGH 类比较
		if s, isStr := result.(string); isStr {
			switch strings.ToUpper(strings.TrimSpace(s)) {
			case "CRITICAL":
				return float64(4)
			case "HIGH":
				return float64(3)
			case "MEDIUM":
				return float64(2)
			case "LOW":
				return float64(1)
			}
		}
		return result
	}

	return nil
}

// navigateMap 在嵌套 map 中导航
func (e *Engine) navigateMap(val any, path []string) any {
	for _, key := range path {
		switch v := val.(type) {
		case map[string]any:
			val = v[key]
		default:
			// 尝试 JSON 序列化后重新解析
			bytes, err := json.Marshal(val)
			if err != nil {
				return nil
			}
			var m map[string]any
			if err := json.Unmarshal(bytes, &m); err != nil {
				return nil
			}
			val = m[key]
		}
		if val == nil {
			return nil
		}
	}
	return val
}

// compareValues 比较两个值
// 关键修复 (BUG-03)：字符串 == / != 按字符串比较（原来强转 float64 导致任意非数字字符串比较恒真）；
// 数值比较要求两边均为可解析数字，否则返回错误而非默认 0
func (e *Engine) compareValues(left any, op string, right any) (bool, error) {
	// 相等性比较：两边均为字符串（或一边为字符串且另一边无法转数字）时按字符串比较
	if op == "==" || op == "!=" {
		leftStr, leftIsStr := left.(string)
		rightStr, rightIsStr := right.(string)
		if leftIsStr && rightIsStr {
			if op == "==" {
				return leftStr == rightStr, nil
			}
			return leftStr != rightStr, nil
		}
		// 一边是字符串但另一边是数字：尝试把字符串转数字，失败则不相等
		if leftIsStr || rightIsStr {
			leftF := toFloat64(left)
			rightF := toFloat64(right)
			// toFloat64 对非数字字符串返回 0 —— 检查是否真的能转
			leftNum := isNumericValue(left)
			rightNum := isNumericValue(right)
			if !leftNum && !rightNum {
				// 两边都是不可转数字的字符串
				equal := fmt.Sprintf("%v", left) == fmt.Sprintf("%v", right)
				if op == "==" {
					return equal, nil
				}
				return !equal, nil
			}
			_ = leftF
			_ = rightF
		}
	}

	leftF, leftOK := numericValue(left)
	rightF, rightOK := numericValue(right)
	if !leftOK || !rightOK {
		// 非数值比较运算符无法执行
		return false, fmt.Errorf("cannot compare non-numeric values with operator %s (left=%v, right=%v)", op, left, right)
	}

	switch op {
	case ">":
		return leftF > rightF, nil
	case "<":
		return leftF < rightF, nil
	case ">=":
		return leftF >= rightF, nil
	case "<=":
		return leftF <= rightF, nil
	case "==":
		return leftF == rightF, nil
	case "!=":
		return leftF != rightF, nil
	}
	return false, fmt.Errorf("unknown operator: %s", op)
}

// isNumericValue 判断值是否为数字类型或可解析的数字字符串
func isNumericValue(val any) bool {
	_, ok := numericValue(val)
	return ok
}

// numericValue 尝试将值转为 float64
func numericValue(val any) (float64, bool) {
	switch v := val.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return f, err == nil
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	default:
		return 0, false
	}
}

// renderTemplate 渲染模板变量
func (e *Engine) renderTemplate(input any, ctx *WorkflowContext) any {
	switch v := input.(type) {
	case string:
		return e.renderString(v, ctx)
	case map[string]any:
		result := make(map[string]any)
		for k, val := range v {
			result[k] = e.renderTemplate(val, ctx)
		}
		return result
	case []any:
		result := make([]any, len(v))
		for i, val := range v {
			result[i] = e.renderTemplate(val, ctx)
		}
		return result
	default:
		return input
	}
}

// renderString 渲染字符串中的 {{ }} 模板
func (e *Engine) renderString(s string, ctx *WorkflowContext) string {
	return e.templateRe.ReplaceAllStringFunc(s, func(match string) string {
		// 提取变量名
		varName := strings.TrimSpace(match[2 : len(match)-2])

		// trigger.payload → ctx.TriggerData
		parts := strings.SplitN(varName, ".", 2)
		if parts[0] == "trigger" {
			if len(parts) == 1 {
				// 返回整个 trigger data
				if bytes, err := json.Marshal(ctx.TriggerData); err == nil {
					return string(bytes)
				}
				return ""
			}
			val := e.navigateMap(ctx.TriggerData, strings.Split(parts[1], "."))
			if val == nil {
				return ""
			}
			return fmt.Sprintf("%v", val)
		}

		// 从步骤输出解析
		val := e.resolveValue(varName, ctx)
		if val == nil {
			return ""
		}
		return fmt.Sprintf("%v", val)
	})
}

// trimExecutions 淘汰超出上限的旧执行记录（PERF-01：防止长期运行内存无上限增长）
func (e *Engine) trimExecutions() {
	var all []*models.WorkflowExecution
	e.executions.Range(func(key, value any) bool {
		exec := value.(*models.WorkflowExecution)
		// 不淘汰仍在运行中的执行
		if exec.Status != "running" {
			all = append(all, exec)
		}
		return true
	})
	if len(all) <= e.maxExecutions {
		return
	}
	// 按开始时间升序，删除最旧的
	sort.Slice(all, func(i, j int) bool {
		return all[i].StartTime.Before(all[j].StartTime)
	})
	excess := len(all) - e.maxExecutions
	for i := 0; i < excess; i++ {
		e.executions.Delete(all[i].WorkflowID)
	}
}

// StartAutoTrigger 启动 MQTT/传感器数据自动触发工作流（ARCH-01：打通核心业务闭环）
// 订阅 NATS 统一遥测主题 edgelite.sensors.>，按工作流 trigger.topic 与
// trigger.condition 匹配后异步触发，并带冷却防抖（默认 60s）防止告警风暴
func (e *Engine) StartAutoTrigger() {
	if e.bridge == nil {
		return
	}
	err := e.bridge.SubscribeNATS("edgelite.sensors.>", func(msg *nats.Msg) {
		e.handleSensorMessage(msg.Subject, msg.Data)
	})
	if err != nil {
		e.logger.Errorf("Failed to subscribe sensor telemetry for workflow auto-trigger: %v", err)
		return
	}
	e.logger.Info("Workflow auto-trigger enabled (subscribed to edgelite.sensors.>)")
}

// handleSensorMessage 处理传感器遥测消息并匹配工作流触发器
func (e *Engine) handleSensorMessage(subject string, payload []byte) {
	// NATS subject → MQTT topic: edgelite.sensors.vibration.line1 → sensors/vibration/line1
	topic := subject
	if strings.HasPrefix(topic, "edgelite.") {
		topic = strings.TrimPrefix(topic, "edgelite.")
	}
	topic = strings.ReplaceAll(topic, ".", "/")

	// 解析载荷
	var data map[string]any
	if err := json.Unmarshal(payload, &data); err != nil {
		return
	}

	// 遍历已加载的工作流，匹配 MQTT 通配符主题
	for _, wf := range e.ListWorkflows() {
		if wf.Trigger.Source != "mqtt" || wf.Trigger.Topic == "" {
			continue
		}
		if !mqttTopicMatch(wf.Trigger.Topic, topic) {
			continue
		}

		// 冷却防抖检查
		if !e.checkCooldown(wf.Name) {
			continue
		}

		// 条件检查（如 value > 50）
		if wf.Trigger.Condition != "" {
			ok, err := e.checkTriggerCondition(wf.Trigger.Condition, data)
			if err != nil || !ok {
				if err != nil {
					e.logger.Debugf("Workflow %s trigger condition error: %v", wf.Name, err)
				}
				continue
			}
		}

		// 异步触发（payload 作为 trigger data）
		triggerData := map[string]any{
			"topic":   topic,
			"payload": data,
		}
		exec, err := e.Trigger(wf.Name, triggerData)
		if err != nil {
			e.logger.Warnf("Auto-trigger workflow %s failed: %v", wf.Name, err)
		} else {
			e.logger.Infof("Sensor data on %s auto-triggered workflow %s (execution: %s)", topic, wf.Name, exec.WorkflowID)
		}
	}
}

// checkCooldown 冷却防抖：同一工作流在冷却间隔内只触发一次
func (e *Engine) checkCooldown(workflowName string) bool {
	now := time.Now()
	if v, ok := e.triggerCooldowns.Load(workflowName); ok {
		if last, ok := v.(time.Time); ok && now.Sub(last) < e.triggerCooldown {
			return false
		}
	}
	e.triggerCooldowns.Store(workflowName, now)
	return true
}

// checkTriggerCondition 检查触发条件（如 "value > 50"）
func (e *Engine) checkTriggerCondition(condition string, data map[string]any) (bool, error) {
	operators := []string{">=", "<=", "!=", "==", ">", "<"}
	for _, op := range operators {
		idx := strings.Index(condition, op)
		if idx <= 0 {
			continue
		}
		field := strings.TrimSpace(condition[:idx])
		valueExpr := strings.TrimSpace(condition[idx+len(op):])
		valueExpr = strings.Trim(valueExpr, `"'`)

		actual := extractMetricValue(data, field)
		if actual == nil {
			return false, nil // 字段缺失不触发
		}

		target, err := strconv.ParseFloat(valueExpr, 64)
		if err != nil {
			// 非数值条件按字符串相等判断
			s := fmt.Sprintf("%v", actual)
			switch op {
			case "==":
				return s == valueExpr, nil
			case "!=":
				return s != valueExpr, nil
			}
			return false, fmt.Errorf("cannot compare %v with %s", actual, valueExpr)
		}

		f, ok := numericValue(actual)
		if !ok {
			return false, fmt.Errorf("field %s is not numeric: %v", field, actual)
		}
		switch op {
		case ">":
			return f > target, nil
		case "<":
			return f < target, nil
		case ">=":
			return f >= target, nil
		case "<=":
			return f <= target, nil
		case "==":
			return f == target, nil
		case "!=":
			return f != target, nil
		}
	}
	return false, fmt.Errorf("no valid operator in trigger condition: %s", condition)
}

// extractMetricValue 从传感器数据中提取指标值
// 支持: 顶层字段 / metrics.map 字段 / 第一个指标值 (字段名为 "value" 时)
func extractMetricValue(data map[string]any, field string) any {
	if v, ok := data[field]; ok && v != nil {
		return v
	}
	// processed 信封: {"device_id":..., "metrics": {"value": 5.2}}
	if metrics, ok := data["metrics"].(map[string]any); ok {
		if v, ok := metrics[field]; ok && v != nil {
			return v
		}
		// "value" 字段兜底取第一个指标
		if field == "value" {
			for _, v := range metrics {
				return v
			}
		}
	}
	// 原始 MQTT 载荷: {"value": 5.2} 由 payload 嵌套
	if payload, ok := data["payload"].(map[string]any); ok {
		if v, ok := payload[field]; ok && v != nil {
			return v
		}
		if metrics, ok := payload["metrics"].(map[string]any); ok {
			if v, ok := metrics[field]; ok && v != nil {
				return v
			}
			if field == "value" {
				for _, v := range metrics {
					return v
				}
			}
		}
	}
	return nil
}

// mqttTopicMatch MQTT 通配符主题匹配（支持 + 单层与 # 多层通配符）
func mqttTopicMatch(pattern, topic string) bool {
	if pattern == topic {
		return true
	}
	patternLevels := strings.Split(pattern, "/")
	topicLevels := strings.Split(topic, "/")
	for i, p := range patternLevels {
		if p == "#" {
			return true // # 匹配剩余所有层级
		}
		if i >= len(topicLevels) {
			return false
		}
		if p != "+" && p != topicLevels[i] {
			return false
		}
	}
	return len(patternLevels) == len(topicLevels)
}

// GetExecution 获取执行状态
func (e *Engine) GetExecution(workflowID string) (*models.WorkflowExecution, bool) {
	val, ok := e.executions.Load(workflowID)
	if !ok {
		return nil, false
	}
	exec := val.(*models.WorkflowExecution)
	return exec, true
}

// ListExecutions 列出所有执行（按开始时间倒序）
func (e *Engine) ListExecutions() []*models.WorkflowExecution {
	var result []*models.WorkflowExecution
	e.executions.Range(func(key, value any) bool {
		result = append(result, value.(*models.WorkflowExecution))
		return true
	})
	// 按开始时间倒序排列
	sort.Slice(result, func(i, j int) bool {
		return result[i].StartTime.After(result[j].StartTime)
	})
	return result
}

// ActiveExecutionCount 返回活跃执行数
func (e *Engine) ActiveExecutionCount() int {
	count := 0
	e.executions.Range(func(key, value any) bool {
		exec := value.(*models.WorkflowExecution)
		if exec.Status == "running" {
			count++
		}
		return true
	})
	return count
}

// WorkflowContext 是工作流执行上下文
type WorkflowContext struct {
	Execution   *models.WorkflowExecution
	TriggerData map[string]any
	StepOutputs map[string]any
	stepMu      sync.RWMutex // 保护 StepOutputs 并发访问
	stepsMu     sync.Mutex   // 保护 Execution.Steps 并发写入
	abortedMu   sync.RWMutex // 保护 aborted 状态
	aborted     bool         // on_failure=abort 中止信号
}

// abort 标记工作流中止
func (ctx *WorkflowContext) abort() {
	ctx.abortedMu.Lock()
	defer ctx.abortedMu.Unlock()
	ctx.aborted = true
}

// isAborted 检查工作流是否已中止（线程安全，可在并行步骤中调用）
func (ctx *WorkflowContext) isAborted() bool {
	ctx.abortedMu.RLock()
	defer ctx.abortedMu.RUnlock()
	return ctx.aborted
}

// toFloat64 将任意值转为 float64
func toFloat64(val any) float64 {
	switch v := val.(type) {
	case float64:
		return v
	case float32:
		return float64(v)
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case string:
		f, _ := strconv.ParseFloat(v, 64)
		return f
	case bool:
		if v {
			return 1
		}
		return 0
	default:
		return 0
	}
}
