package main

import (
	"fmt"
	"regexp"
	"strings"
)

var kernelVersionTokenRE = regexp.MustCompile(`(?i)^v?(\d+)\.(\d+)\.(\d+)([-+][0-9a-z.-]+)?$`)

// normalizeKernelVersion 从完整 build label 或 API version 中取一个完整版本 token，
// 只做前导 v/大小写规范化，不把包含关系当成版本相等。
func normalizeKernelVersion(label string) (string, error) {
	label = strings.TrimSpace(label)
	if label == "" {
		return "", fmt.Errorf("内核版本为空")
	}
	tokens := strings.FieldsFunc(label, func(r rune) bool {
		switch r {
		case ' ', '\t', '\r', '\n', '(', ')', '[', ']', '{', '}', ',', ';', ':', '=':
			return true
		}
		return false
	})
	// 完整 build label 中可能同时出现 go1.26.12；优先取显式 v 前缀 token。
	for _, token := range tokens {
		if len(token) > 1 && (token[0] == 'v' || token[0] == 'V') && kernelVersionTokenRE.MatchString(token) {
			return "v" + strings.TrimPrefix(strings.TrimPrefix(token, "v"), "V"), nil
		}
	}
	// API 通常返回裸 semver；只接受整个 token 完全匹配。
	for _, token := range tokens {
		if kernelVersionTokenRE.MatchString(token) {
			return "v" + strings.TrimPrefix(strings.TrimPrefix(token, "v"), "V"), nil
		}
	}
	return "", fmt.Errorf("无法从 %q 解析完整内核版本 token", label)
}

func kernelVersionsEqual(expectedLabel, actualVersion string) bool {
	expected, err1 := normalizeKernelVersion(expectedLabel)
	actual, err2 := normalizeKernelVersion(actualVersion)
	return err1 == nil && err2 == nil && expected == actual
}
