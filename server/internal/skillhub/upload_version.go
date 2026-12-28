package skillhub

import (
	"math/big"
	"regexp"
	"strings"
)

var numericSkillVersion = regexp.MustCompile(`^[vV]?[0-9]+(\.[0-9]+)*$`)

// 以十分之一为单位递增，避免浮点误差；兼容历史版本的 v 前缀和补丁段。
func nextUploadVersion(labels []string) string {
	maximum, ten := big.NewInt(9), big.NewInt(10)
	for _, label := range labels {
		if !numericSkillVersion.MatchString(label) {
			continue
		}
		parts := strings.Split(strings.TrimLeft(label, "vV"), ".")
		value, _ := new(big.Int).SetString(parts[0], 10)
		value.Mul(value, ten)
		if len(parts) > 1 {
			minor, _ := new(big.Int).SetString(parts[1], 10)
			value.Add(value, minor)
		}
		if value.Cmp(maximum) > 0 {
			maximum.Set(value)
		}
	}
	maximum.Add(maximum, big.NewInt(1))
	major, minor := new(big.Int), new(big.Int)
	major.QuoRem(maximum, ten, minor)
	return major.String() + "." + minor.String()
}
