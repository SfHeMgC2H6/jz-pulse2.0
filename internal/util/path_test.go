package util

import "testing"

func TestSafePathSegment(t *testing.T) {
	bad := []string{"", ".", "..", "../x", "a/b", `a\b`, ".hidden", "C:evil"}
	for _, s := range bad {
		if _, ok := SafePathSegment(s); ok {
			t.Errorf("应拒绝不安全目录名 %q", s)
		}
	}
	good := []string{"demo", "AI 语句美化", "signin-v2"}
	for _, s := range good {
		if got, ok := SafePathSegment(s); !ok || got != s {
			t.Errorf("应接受目录名 %q，得到 %q %v", s, got, ok)
		}
	}
}

func TestIsMediaPath(t *testing.T) {
	ok := []string{
		"/uploads/20260101/0123456789abcdef.webp",
		"/uploads/20260101/0123456789abcdef.mp4",
		"/uploads/legacy/photo.jpg",
	}
	for _, p := range ok {
		if !IsMediaPath(p) {
			t.Errorf("应允许媒体路径 %q", p)
		}
	}
	bad := []string{
		"/uploads/avatars/0123456789abcdef.webp",
		"/uploads/cards/0123456789abcdef.webp",
		"/uploads/plugins/bgm-a.mp3",
		"/uploads/20260101/../x.webp",
		"https://example.com/x.webp",
	}
	for _, p := range bad {
		if IsMediaPath(p) {
			t.Errorf("应拒绝非帖子媒体路径 %q", p)
		}
	}
}
