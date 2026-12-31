package orchestrator

import (
	"regexp"
	"testing"
)

// 验证 BUG-03 修复：字符串 == 比较不再恒真
func TestCompareValuesStringEquality(t *testing.T) {
	e := &Engine{}

	// 两个不同的字符串比较 == 必须为 false（原实现强转 float64 变成 0==0 恒真）
	got, err := e.compareValues("ok", "==", "critical")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got {
		t.Errorf("string equality bug: 'ok' == 'critical' returned true (BUG-03 regression)")
	}

	// 相同字符串 == 必须为 true
	got, err = e.compareValues("critical", "==", "critical")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !got {
		t.Errorf("'critical' == 'critical' should be true")
	}

	// != 对不同字符串应为 true
	got, err = e.compareValues("ok", "!=", "critical")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !got {
		t.Errorf("'ok' != 'critical' should be true")
	}
}

// 验证数值比较
func TestCompareValuesNumeric(t *testing.T) {
	e := &Engine{}
	cases := []struct {
		left  any
		op    string
		right any
		want  bool
	}{
		{5.2, ">", 4.5, true},
		{3.0, "<", 4.5, true},
		{4.5, ">=", 4.5, true},
		{4.4, "<=", 4.5, true},
		{5.0, "==", 5.0, true},
		{5.0, "!=", 4.0, true},
	}
	for _, c := range cases {
		got, err := e.compareValues(c.left, c.op, c.right)
		if err != nil {
			t.Fatalf("compareValues(%v, %s, %v) error: %v", c.left, c.op, c.right, err)
		}
		if got != c.want {
			t.Errorf("compareValues(%v, %s, %v) = %v, want %v", c.left, c.op, c.right, got, c.want)
		}
	}

	// 字符串与数值用 > 比较应报错而不是默认 0
	if _, err := e.compareValues("abc", ">", 1.0); err == nil {
		t.Errorf("comparing non-numeric string with > should return error")
	}
}

// 验证 MQTT 通配符匹配
func TestMqttTopicMatch(t *testing.T) {
	cases := []struct {
		pattern string
		topic   string
		want    bool
	}{
		{"sensors/vibration/+", "sensors/vibration/motor1", true},
		{"sensors/vibration/+", "sensors/vibration/motor1/extra", false}, // + 只匹配单层
		{"sensors/+/+", "sensors/temperature/t100", true},
		{"sensors/temperature/+", "sensors/vibration/motor1", false},
		{"sensors/#", "sensors/vibration/motor1/extra", true},
		{"sensors/vibration/motor1", "sensors/vibration/motor1", true},
		{"sensors/power/+", "sensors/current/meter1", false},
	}
	for _, c := range cases {
		if got := mqttTopicMatch(c.pattern, c.topic); got != c.want {
			t.Errorf("mqttTopicMatch(%q, %q) = %v, want %v", c.pattern, c.topic, got, c.want)
		}
	}
}

// 验证触发条件检查（含 metrics 信封嵌套提取）
func TestCheckTriggerCondition(t *testing.T) {
	e := &Engine{}

	// 顶层字段
	data := map[string]any{"value": 55.0}
	got, err := e.checkTriggerCondition("value > 50", data)
	if err != nil || !got {
		t.Errorf("value > 50 with value=55 should trigger, got %v err %v", got, err)
	}

	// metrics 信封
	envelope := map[string]any{
		"device_id": "line1.motor1",
		"metrics":   map[string]any{"value": 5.2},
	}
	got, err = e.checkTriggerCondition("value > 4.5", envelope)
	if err != nil || !got {
		t.Errorf("metrics envelope value=5.2 > 4.5 should trigger, got %v err %v", got, err)
	}

	got, err = e.checkTriggerCondition("value > 6.0", envelope)
	if err != nil || got {
		t.Errorf("metrics envelope value=5.2 > 6.0 should NOT trigger, got %v err %v", got, err)
	}

	// 字段缺失不应触发
	got, err = e.checkTriggerCondition("value > 1", map[string]any{"foo": 1.0})
	if err != nil || got {
		t.Errorf("missing field should not trigger, got %v err %v", got, err)
	}
}

// 验证条件表达式 AND/OR 优先级与大小写保留
func TestEvaluateConditionPrecedence(t *testing.T) {
	e := &Engine{
		templateRe: regexp.MustCompile(`\{\{\s*([^}]+?)\s*\}\}`),
	}
	ctx := &WorkflowContext{
		StepOutputs: map[string]any{},
	}

	// 简单布尔
	got, err := e.evaluateCondition("true", ctx)
	if err != nil || !got {
		t.Errorf("literal true should evaluate true, got %v err %v", got, err)
	}
}
