package service

import (
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/tiktoken-go/tokenizer"
)

var videoPromptEncoder = sync.OnceValues(func() (tokenizer.Codec, error) {
	// The vocabulary is compiled into the dependency. Initializing the codec
	// never downloads a vocabulary or calls an inference service.
	return tokenizer.Get(tokenizer.Cl100kBase)
})

// Count the prompt as supplied, including whitespace, with no chat wrappers.
func videoPromptTokens(prompt string) (int64, error) {
	if !utf8.ValidString(prompt) {
		return 0, fmt.Errorf("video prompt is not valid UTF-8")
	}
	enc, err := videoPromptEncoder()
	if err != nil {
		return 0, fmt.Errorf("initialize video prompt tokenizer: %w", err)
	}
	count, err := enc.Count(prompt)
	if err != nil {
		return 0, fmt.Errorf("tokenize video prompt: %w", err)
	}
	return int64(count), nil
}

// Models with multiple shots accept additional prompt strings inside arrays
// or objects. Count each prompt separately without tokenizing IDs or settings.
func nativePromptTokens(value any, key string) (int64, error) {
	var total int64
	switch v := value.(type) {
	case string:
		if key == "prompt" || strings.HasSuffix(key, "_prompt") {
			return videoPromptTokens(v)
		}
	case []any:
		for _, elem := range v {
			n, err := nativePromptTokens(elem, key)
			if err != nil {
				return 0, err
			}
			total += n
		}
	case map[string]any:
		for name, elem := range v {
			n, err := nativePromptTokens(elem, name)
			if err != nil {
				return 0, err
			}
			total += n
		}
	}
	return total, nil
}
