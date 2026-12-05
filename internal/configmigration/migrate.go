// Package configmigration moves the fork's config key without loading CPA.
package configmigration

import (
	"bytes"
	"fmt"
	"io"

	"gopkg.in/yaml.v3"
)

const OldID = "cpa-account-concurrency"
const NewID = "cpa-account-concurrency-impace"

// Migrate preserves unknown YAML fields and comments, and refuses ambiguous
// duplicate/alias nodes rather than overwriting another installation's config.
func Migrate(raw []byte) ([]byte, bool, error) {
	var doc yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&doc); err != nil {
		return nil, false, err
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		if err != nil {
			return nil, false, fmt.Errorf("无法解析 YAML 后续内容，拒绝迁移：%w", err)
		}
		return nil, false, fmt.Errorf("配置文件必须只包含一个 YAML 文档，拒绝迁移")
	}
	if len(doc.Content) != 1 {
		return nil, false, fmt.Errorf("配置文件必须包含一个 YAML 对象")
	}
	node := doc.Content[0]
	path := "配置根节点"
	for _, key := range []string{"plugins", "configs"} {
		if err := validateMapping(node, path); err != nil {
			return nil, false, err
		}
		var next *yaml.Node
		for i := 0; i < len(node.Content); i += 2 {
			if node.Content[i].Value == key {
				if next != nil {
					return nil, false, fmt.Errorf("重复的 %s 节点", key)
				}
				next = node.Content[i+1]
			}
		}
		if next == nil {
			return raw, false, nil
		}
		node = next
		path = key
	}
	if err := validateMapping(node, "plugins.configs"); err != nil {
		return nil, false, err
	}
	var old *yaml.Node
	foundNew := false
	for i := 0; i < len(node.Content); i += 2 {
		switch node.Content[i].Value {
		case OldID:
			if old != nil {
				return nil, false, fmt.Errorf("存在重复旧 ID，拒绝迁移")
			}
			old = node.Content[i]
		case NewID:
			foundNew = true
		}
	}
	if old == nil {
		return raw, false, nil
	}
	if foundNew {
		return nil, false, fmt.Errorf("新旧插件配置同时存在，请先人工核对，拒绝覆盖")
	}
	old.Value = NewID
	out, err := yaml.Marshal(&doc)
	return out, true, err
}

// Only inspect the migration path; unrelated merges and plugin payloads are
// preserved. Refuse inherited paths rather than guessing their effective keys.
func validateMapping(node *yaml.Node, path string) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("%s 必须为对象，不能为别名；请先展开后再迁移", path)
	}
	for i := 0; i < len(node.Content); i += 2 {
		if node.Content[i].Tag == "!!merge" || node.Content[i].Kind == yaml.AliasNode {
			return fmt.Errorf("%s 包含 YAML 合并继承或别名键，拒绝迁移；请先展开后再迁移", path)
		}
	}
	return nil
}
