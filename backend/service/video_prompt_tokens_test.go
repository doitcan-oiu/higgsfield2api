package service

import "testing"

func TestNativeShotPrompts(t *testing.T) {
	options := map[string]any{"multi_prompt": []any{map[string]any{"prompt": "hello", "duration": 2}, map[string]any{"prompt": "hello world"}}, "style_prompt": "hi", "model_version": "v2"}
	n, err := nativePromptTokens(options, "")
	if err != nil || n != 4 {
		t.Fatal(n, err)
	}
}

func TestVideoPromptTokensKnownVectors(t *testing.T) {
	// Fixed cl100k_base vectors, not character-count approximations:
	// hello world: [15339, 1917]
	// 你好世界: [57668, 53901, 3574, 244, 98220]
	// 😊: [76460, 232]
	for _, tc := range []struct {
		name, prompt string
		want         int64
	}{
		{"empty", "", 0},
		{"english", "hello world", 2},
		{"english_punctuation", "Hello, world!", 4},
		{"extra_space", "hello  world", 3},
		{"space_only", " ", 1},
		{"chinese", "你好世界", 5},
		{"chinese_punctuation", "你好，世界！", 7},
		{"emoji", "😊", 2},
		{"ordinary_special_token_spelling", "<|endoftext|>", 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The shared encoder must remain deterministic across concurrent
			// requests; race-enabled runs exercise its lazy initialization too.
			for range 20 {
				got, err := videoPromptTokens(tc.prompt)
				if err != nil {
					t.Fatal(err)
				}
				if got != tc.want {
					t.Fatalf("videoPromptTokens(%q) = %d, want %d", tc.prompt, got, tc.want)
				}
			}
		})
	}
}

func TestVideoPromptTokensRejectsInvalidUTF8(t *testing.T) {
	if count, err := videoPromptTokens(string([]byte{0xff})); err == nil || count != 0 {
		t.Fatalf("invalid UTF-8 returned count=%d, err=%v", count, err)
	}
}
