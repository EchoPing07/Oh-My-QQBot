package tool

import (
	"context"
	"testing"
)

// TestParseAttachEmojiForms 覆盖 attach_emoji 的三种形态。
//
// 对齐参考实现 reply.py:236-260 的 anyOf。三种形态走的是**不同下游**：
// 语义匹配进 AttachEmoji（runtime 里按描述检索），引用形态进 AttachPics
// （和 attach_pic 同一条发送通道）。搞错了不会报错，只是「发错了一张图」
// 或者「什么都没发」。
func TestParseAttachEmojiForms(t *testing.T) {
	cases := []struct {
		name     string
		raw      any
		wantDesc string
		wantPic  *AttachPic
		wantErr  bool
	}{
		{
			name:     "省略",
			raw:      nil,
			wantDesc: "",
		},
		{
			name:     "字符串简写",
			raw:      "轻松地自嘲",
			wantDesc: "轻松地自嘲",
		},
		{
			name:     "空字符串视为省略",
			raw:      "   ",
			wantDesc: "",
		},
		{
			name:     "只填 emotion",
			raw:      map[string]any{"emotion": "开心"},
			wantDesc: "开心",
		},
		{
			name:     "只填 content",
			raw:      map[string]any{"content": "猫"},
			wantDesc: "猫",
		},
		{
			name:     "emotion 与 content 合并",
			raw:      map[string]any{"emotion": "开心", "content": "猫"},
			wantDesc: "开心 猫",
		},
		{
			name:    "引用上下文表情包",
			raw:     map[string]any{"msg_id": "m1", "index": float64(2)},
			wantPic: &AttachPic{MsgID: "m1", Index: 2},
		},
		{
			name:    "引用时 index 缺省为 0",
			raw:     map[string]any{"msg_id": "m1"},
			wantPic: &AttachPic{MsgID: "m1", Index: 0},
		},
		{
			name:    "引用时负数 index 归零",
			raw:     map[string]any{"msg_id": "m1", "index": float64(-5)},
			wantPic: &AttachPic{MsgID: "m1", Index: 0},
		},
		{
			name:    "对象里什么都没填",
			raw:     map[string]any{},
			wantErr: true,
		},
		{
			name:    "非法类型",
			raw:     []any{"x"},
			wantErr: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			desc, pic, errMsg := parseAttachEmoji(c.raw)

			if c.wantErr {
				if errMsg == "" {
					t.Errorf("期望报错，实际 desc=%q pic=%v", desc, pic)
				}
				return
			}
			if errMsg != "" {
				t.Fatalf("不该报错: %s", errMsg)
			}
			if desc != c.wantDesc {
				t.Errorf("语义描述 = %q，期望 %q", desc, c.wantDesc)
			}
			if c.wantPic == nil {
				if pic != nil {
					t.Errorf("不该产出图片引用，实际 %+v", pic)
				}
				return
			}
			if pic == nil {
				t.Fatalf("期望图片引用 %+v，实际 nil", c.wantPic)
			}
			if pic.MsgID != c.wantPic.MsgID || pic.Index != c.wantPic.Index {
				t.Errorf("图片引用 = %+v，期望 %+v", pic, c.wantPic)
			}
		})
	}
}

// TestReplyToolPassesAttachEmoji 守「三种形态都真的进了 ReplyRequest」。
//
// 这是接线测试：parseAttachEmoji 单测通过，只证明解析对了；
// 不证明 Execute 把结果放进了请求。少这一条的话，
// 「解析函数好用但没人调用」这种缺陷测不出来（AGENTS 第 49 条同款）。
func TestReplyToolPassesAttachEmoji(t *testing.T) {
	t.Run("语义形态进 AttachEmoji", func(t *testing.T) {
		rt := newFakeRuntime()
		inv := invJSON("reply", `{"msg_id":"m1","reply_reference":"回一句","attach_emoji":{"emotion":"开心","content":"猫"}}`)

		if _, err := NewReplyTool(true).Execute(context.Background(), inv, rt); err != nil {
			t.Fatalf("不该报错: %v", err)
		}
		if len(rt.replyCalls) != 1 {
			t.Fatalf("Reply 调用 %d 次，期望 1", len(rt.replyCalls))
		}
		got := rt.replyCalls[0]
		if got.AttachEmoji != "开心 猫" {
			t.Errorf("AttachEmoji = %q，期望 %q", got.AttachEmoji, "开心 猫")
		}
		if len(got.AttachPics) != 0 {
			t.Errorf("语义形态不该产出 AttachPics，实际 %+v", got.AttachPics)
		}
	})

	t.Run("字符串形态进 AttachEmoji", func(t *testing.T) {
		rt := newFakeRuntime()
		inv := invJSON("reply", `{"msg_id":"m1","reply_reference":"回一句","attach_emoji":"自嘲"}`)

		if _, err := NewReplyTool(true).Execute(context.Background(), inv, rt); err != nil {
			t.Fatalf("不该报错: %v", err)
		}
		if rt.replyCalls[0].AttachEmoji != "自嘲" {
			t.Errorf("AttachEmoji = %q", rt.replyCalls[0].AttachEmoji)
		}
	})

	t.Run("引用形态进 AttachPics", func(t *testing.T) {
		rt := newFakeRuntime()
		inv := invJSON("reply", `{"msg_id":"m1","reply_reference":"回一句","attach_emoji":{"msg_id":"ctx-msg","index":1}}`)

		if _, err := NewReplyTool(true).Execute(context.Background(), inv, rt); err != nil {
			t.Fatalf("不该报错: %v", err)
		}
		got := rt.replyCalls[0]
		if got.AttachEmoji != "" {
			t.Errorf("引用形态不该填 AttachEmoji，实际 %q", got.AttachEmoji)
		}
		if len(got.AttachPics) != 1 {
			t.Fatalf("AttachPics = %+v，期望 1 条", got.AttachPics)
		}
		if got.AttachPics[0].MsgID != "ctx-msg" || got.AttachPics[0].Index != 1 {
			t.Errorf("AttachPic = %+v", got.AttachPics[0])
		}
	})

	t.Run("引用形态与 attach_pic 并存", func(t *testing.T) {
		// 两者都是「把上下文里的图重新发出去」，不该互相覆盖。
		rt := newFakeRuntime()
		inv := invJSON("reply", `{"msg_id":"m1","reply_reference":"回一句",
			"attach_pic":[{"msg_id":"pic-msg","index":0}],
			"attach_emoji":{"msg_id":"emoji-msg","index":0}}`)

		if _, err := NewReplyTool(true).Execute(context.Background(), inv, rt); err != nil {
			t.Fatalf("不该报错: %v", err)
		}
		got := rt.replyCalls[0]
		if len(got.AttachPics) != 2 {
			t.Fatalf("AttachPics = %+v，期望 2 条（图片 + 表情包）", got.AttachPics)
		}
		if got.AttachPics[0].MsgID != "pic-msg" || got.AttachPics[1].MsgID != "emoji-msg" {
			t.Errorf("顺序或内容不对: %+v", got.AttachPics)
		}
	})

	t.Run("格式错误直接拒绝", func(t *testing.T) {
		rt := newFakeRuntime()
		inv := invJSON("reply", `{"msg_id":"m1","reply_reference":"回一句","attach_emoji":{}}`)

		res, err := NewReplyTool(true).Execute(context.Background(), inv, rt)
		if err != nil {
			t.Fatalf("不该返回 error: %v", err)
		}
		if !res.IsError {
			t.Errorf("空对象应返回错误结果，实际 %+v", res)
		}
		if len(rt.replyCalls) != 0 {
			t.Errorf("参数错误时不该真的发送，实际 Reply 调用 %d 次", len(rt.replyCalls))
		}
	})
}

// TestReplySchemaHasAttachEmoji 守「schema 里真的暴露了这个参数」。
//
// 只实现 Execute 里的解析是不够的：schema 没暴露，模型根本不会填。
// 这是「代码看起来完整，只是永远用不上」的典型形态。
func TestReplySchemaHasAttachEmoji(t *testing.T) {
	schema := NewReplyTool(true).Schema()

	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatal("schema 没有 properties")
	}
	raw, ok := props["attach_emoji"]
	if !ok {
		t.Fatal("schema 缺少 attach_emoji 参数")
	}
	field, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("attach_emoji 声明不是对象: %T", raw)
	}
	// 必须有 anyOf 三种形态。
	anyOf, ok := field["anyOf"].([]any)
	if !ok {
		t.Fatalf("attach_emoji 应声明 anyOf（三种形态），实际 %+v", field)
	}
	if len(anyOf) != 3 {
		t.Errorf("anyOf 有 %d 种形态，期望 3 种（对象/字符串/引用）", len(anyOf))
	}
}
