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
// （deliverableItems 风格、Aras 原始对象风格、前端额外资讯包装风格并存）。
// 前端额外资讯元素的形状为 {itemData:{...}, itemId, itemTypeId, itemTypeName,
// label}：物件真实字段在 itemData 内，itemId 是物件 ID，itemTypeName 是关系名
// （如 link_ItemTags）不能当作物件类型。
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
	// ItemID 是额外资讯包装结构里的物件 ID（顶层无 id/@aras.id 时使用）。
	ItemID flexibleString `json:"itemId"`
	// ItemData 是额外资讯包装结构里的物件原始对象，字段取值优先于顶层。
	ItemData *generatedDeliverableFields `json:"itemData"`
}

// UnmarshalJSON 按精确键名取值，避免 encoding/json 的大小写不敏感匹配把
// 真实数据里的 "itemtype"（数组）误当成 "itemType" 字段导致整元素解析失败。
func (g *generatedDeliverableFields) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	pick := func(dst *flexibleString, key string) {
		v, ok := raw[key]
		if !ok || len(v) == 0 || string(v) == "null" {
			return
		}
		var s flexibleString
		if err := s.UnmarshalJSON(v); err == nil {
			*dst = s
		}
	}
	*g = generatedDeliverableFields{}
	pick(&g.ID, "id")
	pick(&g.ArasID, "@aras.id")
	pick(&g.ItemID, "itemId")
	pick(&g.Label, "label")
	pick(&g.KeyedName, "keyed_name")
	pick(&g.ArasKeyedName, "@aras.keyed_name")
	pick(&g.Name, "name")
	pick(&g.ItemType, "itemType")
	pick(&g.ArasType, "@aras.type")
	pick(&g.ItemTypeID, "itemTypeId")
	pick(&g.ArasTypeID, "@aras.typeId")
	if v, ok := raw["itemData"]; ok && len(v) > 0 && string(v) != "null" {
		var nested generatedDeliverableFields
		if err := json.Unmarshal(v, &nested); err == nil {
			nested.ItemData = nil
			g.ItemData = &nested
		}
	}
	return nil
}

// relatedID 返回物件 ID：额外资讯包装的 itemId → itemData 内 ID → id → @aras.id。
func (g generatedDeliverableFields) relatedID() flexibleString {
	if g.ItemID != "" {
		return g.ItemID
	}
	if g.ItemData != nil {
		if id := g.ItemData.relatedID(); id != "" {
			return id
		}
	}
	if g.ID != "" {
		return g.ID
	}
	return g.ArasID
}

// displayName 返回物件显示名：包装 label → itemData 内名称 → 顶层名称。
func (g generatedDeliverableFields) displayName() flexibleString {
	if g.Label != "" {
		return g.Label
	}
	if g.ItemData != nil {
		if n := g.ItemData.displayName(); n != "" {
			return n
		}
	}
	if g.KeyedName != "" {
		return g.KeyedName
	}
	if g.ArasKeyedName != "" {
		return g.ArasKeyedName
	}
	return g.Name
}

// relatedType 返回物件类型名：优先 itemData 内的真实类型，其次 itemType/@aras.type。
// 包装结构的 itemTypeName（关系名）不参与取值。
func (g generatedDeliverableFields) relatedType() flexibleString {
	if g.ItemData != nil {
		if t := g.ItemData.relatedType(); t != "" {
			return t
		}
	}
	if g.ItemType != "" {
		return g.ItemType
	}
	return g.ArasType
}

// relatedTypeID 返回物件类型 ID：itemData 内类型 ID → itemTypeId → @aras.typeId。
func (g generatedDeliverableFields) relatedTypeID() flexibleString {
	if g.ItemData != nil {
		if id := g.ItemData.relatedTypeID(); id != "" {
			return id
		}
	}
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
