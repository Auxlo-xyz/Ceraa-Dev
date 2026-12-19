package internal

import (
	"testing"
	"time"
)

func TestProseRewriteGates(t *testing.T) {
	dir := t.TempDir()
	ids := map[string]bool{"clm_a": true, "clm_b": true, "clm_c": true, "clm_d": true, "clm_e": true}
	now := time.Now()
	if !proseRewriteDue(dir, ids, 100, now) {
		t.Fatal("first rewrite should be due")
	}
	recordProseRewrite(dir, ids, now)
	if proseRewriteDue(dir, ids, 100, now.Add(10*time.Minute)) {
		t.Fatal("rewrite inside cold interval")
	}
	if proseRewriteDue(dir, ids, 100, now.Add(2*time.Hour)) {
		t.Fatal("rewrite with zero churn")
	}
	changed := map[string]bool{"clm_a": true, "clm_b": true, "clm_c": true, "clm_d": true, "clm_f": true}
	if !proseRewriteDue(dir, changed, 100, now.Add(2*time.Hour)) {
		t.Fatal("20 percent churn should be due")
	}
	if !proseRewriteDue(dir, ids, 5000, now.Add(2*time.Hour)) {
		t.Fatal("oversize core should be due")
	}
}

func TestProseHardRuleCoverage(t *testing.T) {
	input := "- [clm_aaa] (constraint) Never push without asking.\n- [clm_bbb] (preference) Prefers blue.\n"
	hard := hardRuleIDs(input)
	if !hard["clm_aaa"] || hard["clm_bbb"] {
		t.Fatalf("hard ids = %v", hard)
	}
	ids := map[string]bool{"clm_aaa": true, "clm_bbb": true}
	if proseStillValid("Prefers blue. [clm_bbb]", ids, hard) {
		t.Fatal("rewrite dropping a hard rule accepted")
	}
	if !proseStillValid("Never push. [clm_aaa] Prefers blue. [clm_bbb]", ids, hard) {
		t.Fatal("valid rewrite rejected")
	}
	if proseStillValid("Never push. [clm_aaa] Invented. [clm_999]", ids, hard) {
		t.Fatal("rewrite citing a dead claim accepted")
	}
}
