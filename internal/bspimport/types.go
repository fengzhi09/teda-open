// Package bspimport 读取候选能力并提出职业建议，不写配置，不授予执行权限。
package bspimport

// File 是浏览器主动交付的文件，不接受用路径读取主机文件。
type File struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

type Result struct {
	Items    []Item   `json:"items"`
	Warnings []string `json:"warnings"`
}

// Item 由来源 ID 和逐项内容摘要共同定位，服务配置绝不进入候选对象。
type Item struct {
	ID                  string   `json:"id"`
	SHA256              string   `json:"sha256"`
	Kind                string   `json:"kind"`
	Name                string   `json:"name"`
	Source              string   `json:"source"`
	Local               bool     `json:"local"`
	Description         string   `json:"description"`
	Transport           string   `json:"transport"`
	EnvKeys             []string `json:"env_keys,omitempty"`
	Status              string   `json:"status"`
	SuiteID             string   `json:"suite_id"`
	Profession          string   `json:"profession"`
	Reason              string   `json:"reason"`
	Text                string   `json:"-"`
	suiteHint, roleHint string
}

type Destination struct {
	SuiteID    string `json:"suite_id"`
	SuiteName  string `json:"suite_name"`
	Profession string `json:"profession"`
	Name       string `json:"name"`
}
