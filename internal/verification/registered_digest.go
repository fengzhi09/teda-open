package verification

import (
	"teda/internal/runmodel"
)

// RegisteredVerifierDigest 返回验收档位的原登记摘要。
//
// 目标断言绑定后的档位把本次断言路径写入 AllowedPaths，不能直接参与原登记摘要重算；
// 这里复用 registeredVerifierProfile 恢复原登记内容（自动登记的允许路径从固定资料还原），
// 再按既有 ProfileDigest 计算摘要。登记内容或固定资料无法辨认时返回错误，调用方不得
// 把它当作登记未变，也不得在后台另造识别方法。
func RegisteredVerifierDigest(p runmodel.VerifierProfile, image string) (string, error) {
	return RegisteredVerifierDigestWithBudget(p, image, runmodel.TreeBudget{})
}

// RegisteredVerifierDigestWithBudget 按给定有效单棵树预算重算原登记摘要。
func RegisteredVerifierDigestWithBudget(p runmodel.VerifierProfile, image string, budget runmodel.TreeBudget) (string, error) {
	orig, err := registeredVerifierProfile(p)
	if err != nil {
		return "", err
	}
	return ProfileDigestWithBudget(orig, image, budget)
}
