package models

// Message 是面向用户的结构化文案（i18n 兼容扩展，与 Cupbearer-WebUI
// internal/models/message.go 同形）：消费端按 code 查字典并用 params
// 插值；未登记时回退 text（中文原文，参数已代入）。既有字符串字段保留
// 不动（兼容扩展原则），结构化信息一律以伴生新字段/新数组下发。
//
// code 为 snake_case，按子系统前缀分组（preflight_ / validate_ /
// discovery_ / bootstrap_ / run_ ...），同一模板不同参数共用一个 code。
type Message struct {
	// Code 是稳定的机器键。
	Code string `json:"code"`
	// Params 是字典插值参数（只放展示所需的标量或列表）。
	Params map[string]any `json:"params,omitempty"`
	// Text 是中文原文回退。
	Text string `json:"text,omitempty"`
}

// Msg 构造一个结构化文案。
func Msg(code string, text string, params map[string]any) Message {
	return Message{Code: code, Params: params, Text: text}
}

// Plain 构造一个没有登记键的纯回退文案。
func Plain(text string) Message {
	return Message{Text: text}
}

// Ref 返回指针形态（配合 omitempty 的可选字段）；空文案返回 nil。
func (m Message) Ref() *Message {
	if m.Code == "" && m.Text == "" {
		return nil
	}
	return &m
}

// MessageText 是空安全取值：nil 指针返回空串。
func MessageText(m *Message) string {
	if m == nil {
		return ""
	}
	return m.Text
}
