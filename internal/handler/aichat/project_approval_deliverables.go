package aichat

// 本文件实现其他页面类型下项目任务汇报的产出行生成：当本轮数据源为顶层
// projectTask_itemData 时，AdditionalItems（额外资讯）与 singleData 页面的
// 当前单不再只是分析背景，而是作为工作产出候选，由后端自动转成产出行追加
// 进草案 form.deliverables。模型依旧不输出 deliverables。
//
// 生成行规则（与前端产出行同构的新增行）：
//   - id 为空、clientId 由后端生成（uuid）、ownerIdentityId 为当前回报人、
//     action 为 "add"；
//   - relatedId 取物件 ID（id 或 @aras.id，兼容字符串/对象引用编码），
//     name 取 label/keyed_name/name，relatedType 取 itemType/@aras.type，
//     relatedTypeId 取 itemTypeId/@aras.typeId；
//   - raw 保留原始对象原样（前端可能需要完整资料）；
//   - 没有物件 ID 的元素跳过（不生成垃圾行）；
//   - 与基线 deliverables 按 relatedId 去重，同一物件跨轮重复携带不重复加。

import (
	"encoding/json"

	"github.com/google/uuid"
)

// generatedDeliverableFields 是产出资料来源对象中可映射字段的容错提取
// （deliverableItems 风格与 Aras 原始对象风格并存）。
type generatedDeliverableFields struct {
	ID            flexibleString `json:"id"`
	ArasID        flexibleString `json:"@aras.id"`
	Name          flexibleString `json:"name"`
	Label         flexibleString `json:"label"`
	KeyedName     flexibleString `json:"keyed_name"`
	ArasKeyedName flexibleString `json:"@aras.keyed_name"`
	ItemType      flexibleString `json:"itemType"`
	ArasType      flexibleString `json:"@aras.type"`
	ItemTypeID    flexibleString `json:"itemTypeId"`
	ArasTypeID    flexibleString `json:"@aras.typeId"`
}

// relatedID 返回物件 ID：优先 id，其次 @aras.id。
func (g generatedDeliverableFields) relatedID() flexibleString {
	if g.ID != "" {
		return g.ID
	}
	return g.ArasID
}

// displayName 返回物件显示名：label、keyed_name、@aras.keyed_name、name 依序。
func (g generatedDeliverableFields) displayName() flexibleString {
	if g.Label != "" {
		return g.Label
	}
	if g.KeyedName != "" {
		return g.KeyedName
	}
	if g.ArasKeyedName != "" {
		return g.ArasKeyedName
	}
	return g.Name
}

// relatedType 返回物件类型名：itemType 或 @aras.type。
func (g generatedDeliverableFields) relatedType() flexibleString {
	if g.ItemType != "" {
		return g.ItemType
	}
	return g.ArasType
}

// relatedTypeID 返回物件类型 ID：itemTypeId 或 @aras.typeId。
func (g generatedDeliverableFields) relatedTypeID() flexibleString {
	if g.ItemTypeID != "" {
		return g.ItemTypeID
	}
	return g.ArasTypeID
}

// buildGeneratedDeliverables 把本轮产出资料（AdditionalItems 数组或单对象，
// 以及 singleData 页面当前单）转换为产出行候选数组。只生成有物件 ID 的行，
// 行内 raw 保留原始对象原样；ownerIdentityID 为当前回报人。
func buildGeneratedDeliverables(additionalItems, singleDataItem json.RawMessage, ownerIdentityID string) []json.RawMessage {
	var elems []json.RawMessage
	if rawPayloadPresent(additionalItems) {
		if err := json.Unmarshal(additionalItems, &elems); err != nil {
			// 非数组：单对象（或无法解析的内容）按单个元素处理。
			elems = []json.RawMessage{additionalItems}
		}
	}
	if rawPayloadPresent(singleDataItem) {
		elems = append(elems, singleDataItem)
	}
	rows := make([]json.RawMessage, 0, len(elems))
	for _, raw := range elems {
		var f generatedDeliverableFields
		if err := json.Unmarshal(raw, &f); err != nil {
			continue
		}
		relatedID := string(f.relatedID())
		if relatedID == "" {
			continue
		}
		row := map[string]interface{}{
			"id":              "",
			"clientId":        uuid.NewString(),
			"ownerIdentityId": ownerIdentityID,
			"action":          "add",
			"relatedId":       relatedID,
		}
		if name := string(f.displayName()); name != "" {
			row["name"] = name
		}
		if rt := string(f.relatedType()); rt != "" {
			row["relatedType"] = rt
		}
		if rti := string(f.relatedTypeID()); rti != "" {
			row["relatedTypeId"] = rti
		}
		row["raw"] = json.RawMessage(raw)
		b, _ := json.Marshal(row)
		rows = append(rows, b)
	}
	return rows
}

// appendGeneratedDeliverables 把生成的产出行追加进表单：基线产出行保持原样
// 在前，生成行追加在后；按 relatedId 去重（relatedId 非空且基线或本轮已出现
// 过则跳过），relatedId 为空的生成行直接追加（不参与去重）。
func appendGeneratedDeliverables(form *ProjectApprovalForm, generated []json.RawMessage) {
	if form == nil || len(generated) == 0 {
		return
	}
	type relatedRef struct {
		RelatedID flexibleString `json:"relatedId"`
	}
	seen := make(map[string]struct{}, len(form.Deliverables))
	for _, raw := range form.Deliverables {
		var f relatedRef
		if err := json.Unmarshal(raw, &f); err == nil && f.RelatedID != "" {
			seen[string(f.RelatedID)] = struct{}{}
		}
	}
	for _, raw := range generated {
		var f relatedRef
		if err := json.Unmarshal(raw, &f); err != nil || f.RelatedID == "" {
			form.Deliverables = append(form.Deliverables, raw)
			continue
		}
		if _, dup := seen[string(f.RelatedID)]; dup {
			continue
		}
		seen[string(f.RelatedID)] = struct{}{}
		form.Deliverables = append(form.Deliverables, raw)
	}
}
