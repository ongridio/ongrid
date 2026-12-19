package auth

// ---------------------------------------------------------------------------
// `use` 声明（access / refresh / ticket）的分流验证
//
// 为什么要有这一条（合并 upstream 时踩到的）：上游 `db537932` 把令牌按 `use` 分了
// 类 —— `VerifyAccess` 只认 `"access"`、`VerifyTicket` 只认 `"ticket"`，
// 而 `SignWithTTL` 从此签的是 **ticket**。现场 H5 会话（一个班次 8h，比平台的
// access TTL 长）原来用 `SignWithTTL` 签"普通 access token"，合并后会被中间件
// 判 `invalid token`（middleware_test 的两条 H5 用例直接红）。
//
// 修法是加 `SignAccessWithTTL`（access 语义 + 调用方 TTL）。这条用例把两侧的语义
// 钉死：谁也别再把 `SignWithTTL` 当会话令牌用、也别把 ticket 当 access 放行。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"
)

func TestSignAccessWithTTLCarriesAccessUse(t *testing.T) {
	s := NewSigner("test-secret-0123456789", 15*time.Minute, 24*time.Hour)
	ctx := context.Background()

	access, err := s.SignAccessWithTTL(Claims{UserID: 42, Role: "mechops_field"}, 8*time.Hour)
	if err != nil {
		t.Fatalf("SignAccessWithTTL: %v", err)
	}
	claims, err := s.VerifyAccess(ctx, access)
	if err != nil {
		t.Fatalf("SignAccessWithTTL 签出的令牌过不了 VerifyAccess: %v", err)
	}
	if claims.Use != "access" {
		t.Errorf("token_use = %q, want access", claims.Use)
	}
	if claims.UserID != 42 || claims.Role != "mechops_field" {
		t.Errorf("claims = (%d,%q), want (42, mechops_field)", claims.UserID, claims.Role)
	}
	// 8h 的 TTL 必须真的生效（平台 accessTTL 只有 15 分钟 —— H5 一个班次用它不够）。
	if claims.ExpiresAt == nil || time.Until(claims.ExpiresAt.Time) < time.Hour {
		t.Errorf("exp = %v, want ≈ now+8h（SignAccessWithTTL 用的是调用方 TTL）", claims.ExpiresAt)
	}
	// access 令牌不能当 ticket 用（反向也不该通）。
	if _, err := s.VerifyTicket(ctx, access); err == nil {
		t.Error("access 令牌居然过了 VerifyTicket（use 分流失效）")
	}

	// ticket 语义保持不变：SignWithTTL 签出的只过 VerifyTicket、不过 VerifyAccess。
	ticket, err := s.SignWithTTL(Claims{UserID: 42, Role: "mechops_field"}, time.Minute)
	if err != nil {
		t.Fatalf("SignWithTTL: %v", err)
	}
	if _, err := s.VerifyTicket(ctx, ticket); err != nil {
		t.Fatalf("SignWithTTL 签出的令牌过不了 VerifyTicket: %v", err)
	}
	if _, err := s.VerifyAccess(ctx, ticket); err == nil {
		t.Error("ticket 令牌居然过了 VerifyAccess（H5 会话令牌就必须是 access，不能靠放宽这条来修）")
	}
}
