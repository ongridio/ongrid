package mechops

import "testing"

// TestAlertLabelClosedSets pins the three answer vocabularies.
//
// 每个闭集的合法值逐个过，非法值（空串 / "1" / "TRUE" / "null" / 近义词）
// 全拒。空串那一格是最重要的一条：gorm 在字段缺省时会写 ""，如果它被当成
// 合法值，"客户端漏写一列"就变成了一个看起来合理的答案。
func TestAlertLabelClosedSets(t *testing.T) {
	cases := []struct {
		name string
		fn   func(string) bool
		ok   []string
		bad  []string
	}{
		{
			name: "is_true",
			fn:   IsValidIsTrue,
			ok:   []string{IsTrueTrue, IsTrueFalse, IsTrueUnknown},
			bad:  []string{"", " ", "1", "0", "TRUE", "false ", "null", "nil", "yes", "unknown "},
		},
		{
			name: "root_cause_confirmed",
			fn:   IsValidRootCause,
			ok:   []string{RootCauseConfirmed, RootCauseSuspected, RootCauseUnknown},
			bad:  []string{"", "CONFIRMED", "confirm", "maybe", "null", "true", "unknown2"},
		},
		{
			name: "rework",
			fn:   IsValidRework,
			ok:   []string{ReworkYes, ReworkNo},
			bad:  []string{"", "true", "false", "YES", "unknown", "1", "0"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, v := range tc.ok {
				if !tc.fn(v) {
					t.Errorf("%s(%q) = false, want true", tc.name, v)
				}
			}
			for _, v := range tc.bad {
				if tc.fn(v) {
					t.Errorf("%s(%q) = true, want false（空串/近义词不是取值集合的成员）", tc.name, v)
				}
			}
		})
	}
	// 三个集合的取值集合互不相同：unknown 同时属于前两个，但 rework 没有
	// unknown —— 这一条钉住"三问不是三个布尔"这个事实。
	if IsValidRework(IsTrueUnknown) {
		t.Fatal("rework 不该接受 unknown：第三问只有是/否两个答案")
	}
}

// TestIsValidLabelAnswerRequiresAllThree 是"不允许部分作答"的探针。
func TestIsValidLabelAnswerRequiresAllThree(t *testing.T) {
	if !IsValidLabelAnswer(IsTrueFalse, RootCauseSuspected, ReworkNo) {
		t.Fatal("三问全答必须通过")
	}
	// 三个位置各缺一次（用空串表达"没答"）。
	if IsValidLabelAnswer("", RootCauseConfirmed, ReworkYes) {
		t.Error("缺 is_true 的答案被判为合法：部分作答不能落库")
	}
	if IsValidLabelAnswer(IsTrueTrue, "", ReworkYes) {
		t.Error("缺 root_cause_confirmed 的答案被判为合法")
	}
	if IsValidLabelAnswer(IsTrueTrue, RootCauseUnknown, "") {
		t.Error("缺 rework 的答案被判为合法")
	}
	// 三态里最容易写错的组合：unknown + unknown + no（用户"什么都没看出来"，
	// 但确实没返修）。这是**合法**答案。
	if !IsValidLabelAnswer(IsTrueUnknown, RootCauseUnknown, ReworkNo) {
		t.Error("unknown/unknown/no 是合法答案（无法判断也是一种回答）")
	}
}

// TestAlertLabelTableName 钉死物理表名：改名会让 AutoMigrate 悄悄建第二张表。
func TestAlertLabelTableName(t *testing.T) {
	if got := (AlertLabel{}).TableName(); got != "mechops_alert_labels" {
		t.Fatalf("AlertLabel.TableName() = %q, want mechops_alert_labels", got)
	}
}
