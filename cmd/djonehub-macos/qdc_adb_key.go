package main

import (
	"crypto/md5"
	"errors"
	"regexp"
	"strings"
)

var qdcADBChallengePattern = regexp.MustCompile(`(?m)^\s*\+QADBKEY:\s*([0-9]{8})\s*$`)

func parseQDCADBChallenge(response string) (string, error) {
	matches := qdcADBChallengePattern.FindAllStringSubmatch(strings.ReplaceAll(response, "\r", ""), -1)
	if len(matches) != 1 {
		return "", errors.New("模块未返回唯一的 8 位 QADBKEY 挑战值")
	}
	return matches[0][1], nil
}

// deriveQDCADBResponse implements the legacy md5-crypt variant used by the
// QDC507 boot image. The response is transient and must never be logged.
func deriveQDCADBResponse(challenge string) (string, error) {
	if len(challenge) != 8 {
		return "", errors.New("QADBKEY 挑战值格式无效")
	}
	for _, value := range challenge {
		if value < '0' || value > '9' {
			return "", errors.New("QADBKEY 挑战值格式无效")
		}
	}
	password := []byte("SH_adb_quectel")
	salt := []byte(challenge)
	magic := []byte("$1$")

	initial := make([]byte, 0, 128)
	initial = append(initial, password...)
	initial = append(initial, magic...)
	initial = append(initial, salt...)
	alternateInput := make([]byte, 0, len(password)*2+len(salt))
	alternateInput = append(alternateInput, password...)
	alternateInput = append(alternateInput, salt...)
	alternateInput = append(alternateInput, password...)
	alternate := md5.Sum(alternateInput)
	for remaining := len(password); remaining > 0; remaining -= 16 {
		count := min(16, remaining)
		initial = append(initial, alternate[:count]...)
	}
	for count := len(password); count > 0; count >>= 1 {
		if count&1 == 1 {
			initial = append(initial, 0)
		} else {
			initial = append(initial, password[0])
		}
	}
	digest := md5.Sum(initial)

	for round := 0; round < 1000; round++ {
		current := make([]byte, 0, 64)
		if round&1 == 1 {
			current = append(current, password...)
		} else {
			current = append(current, digest[:]...)
		}
		if round%3 != 0 {
			current = append(current, salt...)
		}
		if round%7 != 0 {
			current = append(current, password...)
		}
		if round&1 == 1 {
			current = append(current, digest[:]...)
		} else {
			current = append(current, password...)
		}
		digest = md5.Sum(current)
	}

	const alphabet = "./0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	encoded := make([]byte, 0, 22)
	appendQDCBase64 := func(high, middle, low byte, count int) {
		value := uint32(high)<<16 | uint32(middle)<<8 | uint32(low)
		for range count {
			encoded = append(encoded, alphabet[value&0x3f])
			value >>= 6
		}
	}
	appendQDCBase64(digest[0], digest[6], digest[12], 4)
	appendQDCBase64(digest[1], digest[7], digest[13], 4)
	appendQDCBase64(digest[2], digest[8], digest[14], 4)
	appendQDCBase64(digest[3], digest[9], digest[15], 4)
	appendQDCBase64(digest[4], digest[10], digest[5], 4)
	appendQDCBase64(0, 0, digest[11], 2)
	if len(encoded) < 15 {
		return "", errors.New("QADBKEY 响应生成失败")
	}
	return string(encoded[:15]), nil
}
