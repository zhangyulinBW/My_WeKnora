package aichat

// 本文件实现项目任务汇报的交付物解析与产出行生成：
//   - 数据框内平铺的 additionalItems（itemData / projectTask_itemData 顶层）
//     优先作为本任务产出资料；数据框内没有这些平铺字段时，才把请求顶层
//     AdditionalItems（额外资讯）作为产出资料（旧行为）。singleData 页面的
//     当前单是页面候选，平铺字段存在时仍按旧逻辑保留。
//   - 顶层 additionalItems/attachments/images 是外部公共功能字段，仍按原逻辑
//     作为通用背景/消息附件处理；只有数据框内平铺的同名字段才代表本笔回报
//     任务自己的交付物。
//   - 产出由后端自动转成产出行追加进草案 form.deliverables，模型不输出
//     deliverables。除数据框内平铺字段外，当前页面记录（singleData 当前单，
//     或用户明确要求「把当前页面/当前记录作为工作产出或交付物」时的 start
//     itemData 快照）同样由后端按既有行格式转成产出行候选。
//
// 生成行规则（与前端产出行同构的新增行）：
//   - id 为空、clientId 由后端生成（uuid）、ownerIdentityId 为当前回报人、
//     action 为 "add"；
//   - relatedId 取物件 ID（id 或 @aras.id，兼容字符串/对象引用编码），
//     name 取 label/keyed_name/name，relatedType 取 itemType/@aras.type，
//     relatedTypeId 取 itemTypeId/@aras.typeId；
//   - raw 统一为前端额外资讯包装结构 {label,itemId,itemData,itemTypeId,
//     itemTypeName}：已是包装的原样保留，裸记录按映射字段合成并保留原始记录；
//   - 没有物件 ID 的元素跳过（不生成垃圾行）；
//   - 与基线 deliverables 按 relatedId 去重，同一物件跨轮重复携带不重复加。

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/Tencent/WeKnora/internal/types"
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

// reportDeliverableAttachment 是数据框平铺交付物里文件附件的模型侧元数据。
// 只保留可读元数据，不承载 base64 正文（正文由消息附件通道注入）。
type reportDeliverableAttachment struct {
	ID       flexibleString `json:"id,omitempty"`
	FileName string         `json:"file_name,omitempty"`
	FileType string         `json:"file_type,omitempty"`
	FileSize flexibleInt    `json:"file_size,omitempty"`
}

// reportDeliverableImage 是数据框平铺交付物里图片的模型侧元数据。
type reportDeliverableImage struct {
	URL     string `json:"url,omitempty"`
	Caption string `json:"caption,omitempty"`
}

// resolveReportDeliverables 返回本轮回报任务自己的交付物（平铺字段）。
//   - 数据框内出现 additionalItems / attachments / images 任一平铺字段时，
//     以数据框内字段为权威：additionalItems 原样保留，附件/图片归一化为
//     元数据（剥离 base64 正文）；缺失的字段不回填顶层公共字段；
//   - 三个平铺字段都未出现时，由请求顶层公共字段（额外资讯/文件/图片）
//     合成一份并平铺进数据框，即“把绿框字段复制进红框”；顶层字段的原有
//     处理保持不变。
func resolveReportDeliverables(dataRaw json.RawMessage, req *AIChatRequest) *projectReportDeliverables {
	if flat := flatReportDeliverables(dataRaw); flat != nil {
		return flat
	}
	return synthesizeReportDeliverables(req)
}

// dataFrameKey 从数据框对象里按大小写不敏感解析取键：精确匹配优先，其次
// 不区分大小写扫描。OPLM 前端在数据框内用帕斯卡命名（AdditionalItems/
// Attachments/Images），与顶层字段的大小写不敏感语义保持一致。未命中返回
// (nil, false)。
func dataFrameKey(obj map[string]json.RawMessage, name string) (json.RawMessage, bool) {
	if v, ok := obj[name]; ok {
		return v, true
	}
	for k, v := range obj {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return nil, false
}

// flatReportDeliverables 读取数据框内平铺的交付物字段。只要三个键中出现
// 任意一个（包括空数组/null，键名大小写不敏感）就视为本任务有独立交付物
// 定义；全部缺失时返回 nil，交回顶层合成逻辑。
func flatReportDeliverables(raw json.RawMessage) *projectReportDeliverables {
	if !rawPayloadPresent(raw) {
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	additionalItems, hasAdditional := dataFrameKey(obj, "additionalItems")
	attachments, hasAttachments := dataFrameKey(obj, "attachments")
	images, hasImages := dataFrameKey(obj, "images")
	if !hasAdditional && !hasAttachments && !hasImages {
		return nil
	}
	return normalizeReportDeliverables(&projectReportDeliverables{
		AdditionalItems: additionalItems,
		Attachments:     attachments,
		Images:          images,
	})
}

// synthesizeReportDeliverables 把请求顶层公共字段合成到数据框平铺字段。
// 文件/图片只复制元数据，不复制 base64（顶层原文仍按原逻辑处理）。
func synthesizeReportDeliverables(req *AIChatRequest) *projectReportDeliverables {
	if req == nil {
		return nil
	}
	rd := &projectReportDeliverables{}
	if rawPayloadPresent(req.AdditionalItems) {
		rd.AdditionalItems = req.AdditionalItems
	}
	rd.Attachments = reportDeliverableAttachmentMetadata(req.processedAttachments, req.Attachments)
	rd.Images = reportDeliverableImageMetadata(req.processedImages)
	if !rd.present() {
		return nil
	}
	return rd
}

// reportDeliverableAttachmentMetadata 从已处理附件（优先）或原始上传声明里提取
// 文件元数据；URL/Content 等字段不进入数据框交付物字段。
func reportDeliverableAttachmentMetadata(processed types.MessageAttachments, uploads []AIAttachmentUpload) json.RawMessage {
	items := make([]reportDeliverableAttachment, 0, len(processed)+len(uploads))
	if len(processed) > 0 {
		for _, att := range processed {
			item := reportDeliverableAttachment{
				ID:       flexibleString(att.ID),
				FileName: att.FileName,
				FileType: att.FileType,
				FileSize: flexibleInt(att.FileSize),
			}
			if !item.empty() {
				items = append(items, item)
			}
		}
	} else {
		for _, att := range uploads {
			item := reportDeliverableAttachment{
				FileName: att.FileName,
				FileSize: flexibleInt(att.FileSize),
			}
			if !item.empty() {
				items = append(items, item)
			}
		}
	}
	return marshalReportDeliverableSlice(items)
}

// reportDeliverableImageMetadata 从已处理图片里提取 URL/描述元数据。
// 原始内联图片只有 data URI，不复制进数据框交付物字段。
func reportDeliverableImageMetadata(processed types.MessageImages) json.RawMessage {
	items := make([]reportDeliverableImage, 0, len(processed))
	for _, img := range processed {
		item := reportDeliverableImage{URL: img.URL, Caption: img.Caption}
		if item.URL == "" && item.Caption == "" {
			continue
		}
		items = append(items, item)
	}
	return marshalReportDeliverableSlice(items)
}

// normalizeReportDeliverables 归一化数据框内平铺的交付物字段：
// additionalItems 原样保留，attachments/images 从可能的 base64 上传结构
// 降为元数据。
func normalizeReportDeliverables(rd *projectReportDeliverables) *projectReportDeliverables {
	if rd == nil {
		return nil
	}
	return &projectReportDeliverables{
		AdditionalItems: rd.AdditionalItems,
		Attachments:     normalizeReportDeliverableAttachments(rd.Attachments),
		Images:          normalizeReportDeliverableImages(rd.Images),
	}
}

// normalizeReportDeliverableAttachments 读取数据框平铺交付物里的附件（数组或单对象），
// 只保留 id/file_name/file_type/file_size，丢弃 data 等正文载荷。
func normalizeReportDeliverableAttachments(raw json.RawMessage) json.RawMessage {
	if !rawPayloadPresent(raw) {
		return nil
	}
	var elems []reportDeliverableAttachment
	if err := json.Unmarshal(raw, &elems); err != nil {
		var one reportDeliverableAttachment
		if err := json.Unmarshal(raw, &one); err != nil {
			return nil
		}
		elems = []reportDeliverableAttachment{one}
	}
	items := make([]reportDeliverableAttachment, 0, len(elems))
	for _, item := range elems {
		if item.empty() {
			continue
		}
		items = append(items, item)
	}
	return marshalReportDeliverableSlice(items)
}

// normalizeReportDeliverableImages 读取数据框平铺交付物里的图片（数组或单对象），
// 只保留 url/caption，丢弃 data URI。
func normalizeReportDeliverableImages(raw json.RawMessage) json.RawMessage {
	if !rawPayloadPresent(raw) {
		return nil
	}
	var elems []reportDeliverableImage
	if err := json.Unmarshal(raw, &elems); err != nil {
		var one reportDeliverableImage
		if err := json.Unmarshal(raw, &one); err != nil {
			return nil
		}
		elems = []reportDeliverableImage{one}
	}
	items := make([]reportDeliverableImage, 0, len(elems))
	for _, item := range elems {
		if item.URL == "" && item.Caption == "" {
			continue
		}
		items = append(items, item)
	}
	return marshalReportDeliverableSlice(items)
}

// empty 报告附件元数据是否没有任何可读字段。
func (a reportDeliverableAttachment) empty() bool {
	return a.ID == "" && a.FileName == "" && a.FileType == "" && a.FileSize == 0
}

// marshalReportDeliverableSlice 序列化元数据切片；空切片返回 nil（字段省略）。
func marshalReportDeliverableSlice(items interface{}) json.RawMessage {
	b, err := json.Marshal(items)
	if err != nil || len(b) == 0 || string(b) == "null" || string(b) == "[]" {
		return nil
	}
	return json.RawMessage(b)
}

// withFlatReportDeliverables 把平铺交付物字段写进数据框原文（itemData 或
// projectTask_itemData），其余字段原样保留。写入前先清掉同名字段（含
// AdditionalItems/Attachments/Images 等大小写变体），保证进入模型上下文的
// 数据框使用规范小写键且不携带附件/图片的 base64 正文。
func withFlatReportDeliverables(raw json.RawMessage, rd *projectReportDeliverables) (json.RawMessage, error) {
	if rd == nil {
		return raw, nil
	}
	obj := map[string]json.RawMessage{}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, err
		}
	}
	for _, name := range []string{"additionalItems", "attachments", "images"} {
		for k := range obj {
			if strings.EqualFold(k, name) {
				delete(obj, k)
			}
		}
	}
	if len(rd.AdditionalItems) > 0 {
		obj["additionalItems"] = rd.AdditionalItems
	}
	if len(rd.Attachments) > 0 {
		obj["attachments"] = rd.Attachments
	}
	if len(rd.Images) > 0 {
		obj["images"] = rd.Images
	}
	return json.Marshal(obj)
}

// projectDeliverableFile 是随回报任务交付物交付给模型的提取文件：提取内容
// 直接内联。汇报智能体为 quick-answer 模式、不做工具循环，无法通过
// read_file 读取 on_demand 附件，因此内容必须随结构化上下文一次性给出。
type projectDeliverableFile struct {
	FileName string `json:"file_name"`
	FileType string `json:"file_type,omitempty"`
	FileSize int64  `json:"file_size,omitempty"`
	// Content 是附件的提取文本（超过上限时截断并注明）。
	Content string `json:"content,omitempty"`
	// ContentNote 说明提取内容缺失或截断的原因，模型据此如实告知用户。
	ContentNote string `json:"contentNote,omitempty"`
}

// 交付物文件提取内容的内联上限：单文件与合计（字符数）。超出部分不再内联，
// 由 ContentNote 说明，避免把超大文档塞进提示词。
const (
	deliverableFileContentMaxRunes      = 6000
	deliverableFileContentTotalMaxRunes = 30000
)

// buildDeliverableFileContents 把交付物附件的提取文本组装为内联形态。
// 无提取内容的文件保留条目并注明原因（模型不得对没有依据的内容编造）。
func buildDeliverableFileContents(atts types.MessageAttachments) []projectDeliverableFile {
	if len(atts) == 0 {
		return nil
	}
	files := make([]projectDeliverableFile, 0, len(atts))
	total := 0
	for _, att := range atts {
		f := projectDeliverableFile{
			FileName: att.FileName,
			FileType: att.FileType,
			FileSize: att.FileSize,
		}
		content := strings.TrimSpace(att.Content)
		runes := []rune(content)
		switch {
		case len(runes) == 0:
			f.ContentNote = "未能提取到文本内容"
		case total >= deliverableFileContentTotalMaxRunes:
			f.ContentNote = fmt.Sprintf("全部交付物提取内容合计超过 %d 字上限，本轮省略", deliverableFileContentTotalMaxRunes)
		default:
			limit := deliverableFileContentTotalMaxRunes - total
			if limit > deliverableFileContentMaxRunes {
				limit = deliverableFileContentMaxRunes
			}
			if len(runes) > limit {
				f.Content = string(runes[:limit])
				f.ContentNote = fmt.Sprintf("提取内容过长已截断（原 %d 字）", len(runes))
			} else {
				f.Content = content
			}
			total += len([]rune(f.Content))
		}
		files = append(files, f)
	}
	return files
}

// pageItemDeliverableRefs 是「当前页面/当前记录」的指代词。刻意不含「当前
// 任务」：项目回报语境里它指回报任务本身，而不是页面记录。
var pageItemDeliverableRefs = []string{
	"当前页面", "当前页", "本页面", "本页", "这个页面", "这一页", "此页面",
	"当前记录", "当前单", "当前单据", "当前条目", "当前数据", "当前这条",
	"本条记录", "这条记录",
}

// pageItemDeliverableKeywords 是产出/交付物诉求词。
var pageItemDeliverableKeywords = []string{
	"工作产出", "产出物", "交付物", "交付内容", "产出",
}

// pageItemDeliverableConsultMarkers 是询问类表述。命中的是咨询（如「当前
// 页面的产出有哪些？」），不把页面记录自动加入草案。
var pageItemDeliverableConsultMarkers = []string{
	"?", "？", "吗", "什么", "怎么", "如何", "哪些", "哪里", "是否",
	"能不能", "可不可以", "多少",
}

// pageItemDeliverableNegativeMarkers 是否定/移除表述（如「不要把当前页面
// 作为交付物」「移除当前页面的产出」）。
var pageItemDeliverableNegativeMarkers = []string{
	"不要", "不用", "无需", "不需要", "别把", "别将", "取消", "移除", "删除", "删掉",
}

// looksLikePageItemDeliverableRequest 判断用户是否明确要求把当前页面/当前
// 记录作为工作产出或交付物。询问与否定表述不命中，避免把「当前页面的产出
// 有哪些」这类咨询当成新增产出的指令。
func looksLikePageItemDeliverableRequest(message string) bool {
	msg := strings.TrimSpace(message)
	if msg == "" {
		return false
	}
	for _, marker := range pageItemDeliverableNegativeMarkers {
		if strings.Contains(msg, marker) {
			return false
		}
	}
	for _, marker := range pageItemDeliverableConsultMarkers {
		if strings.Contains(msg, marker) {
			return false
		}
	}
	hasRef := false
	for _, ref := range pageItemDeliverableRefs {
		if strings.Contains(msg, ref) {
			hasRef = true
			break
		}
	}
	if !hasRef {
		return false
	}
	for _, kw := range pageItemDeliverableKeywords {
		if strings.Contains(msg, kw) {
			return true
		}
	}
	return false
}

// resolvePageItemDeliverable 返回本轮应作为产出候选的当前页面记录：
//   - singleData 页面：当前单始终作为候选（既有行为，工作产出就是该页面数据）；
//   - projectApproval 页面：itemData 是四数组回报载荷而不是页面记录，不参与；
//   - 其他页面：仅当用户明确要求把当前页面/当前记录作为工作产出或交付物，
//     且 itemData 与 projectTask_itemData 并存（此时 itemData 才是页面记录）
//     时参与。
//
// pageItem 由调用方按「请求 > 项目签审上下文 > start itemData 快照」回填，
// 后续消息省略页面数据时仍能读到 start 的当前记录。返回 nil 表示本轮不追加。
func resolvePageItemDeliverable(page *AIPageContext, projectTaskData bool, message string, pageItem json.RawMessage) json.RawMessage {
	if !rawPayloadPresent(pageItem) {
		return nil
	}
	pageType := ""
	if page != nil {
		pageType = page.PageType
	}
	if pageType == PageTypeProjectApproval {
		return nil
	}
	if pageType == "singleData" {
		return pageItem
	}
	if projectTaskData && looksLikePageItemDeliverableRequest(message) {
		return pageItem
	}
	return nil
}

// buildGeneratedDeliverables 把本轮产出资料（数据框平铺交付物的 AdditionalItems
// 数组或单对象，以及当前页面记录 pageItem）转换为产出行候选数组。数组载荷
// 逐元素展开，单对象按单个元素处理；pageItem 若是 {"masterItem": {...}} 的
// 页面数据框包装，会自动解包出真实页面记录。行格式沿用既有产出行：id 为空、
// clientId 后端生成、ownerIdentityId 为当前回报人、action 为 add；raw 统一为
// 额外资讯包装结构（裸记录合成 itemData，已是包装的原样保留）。
func buildGeneratedDeliverables(additionalItems, pageItem json.RawMessage, ownerIdentityID string) []json.RawMessage {
	var elems []json.RawMessage
	elems = appendDeliverableElements(elems, additionalItems)
	elems = appendPageItemElements(elems, pageItem)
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
		row["raw"] = buildDeliverableRaw(raw, f)
		b, _ := json.Marshal(row)
		rows = append(rows, b)
	}
	return rows
}

// generatedDeliverableRaw 是产出行 raw 的统一形态（与前端额外资讯包装
// 同构）：label/itemId/itemData/itemTypeId/itemTypeName。裸记录（singleData
// 当前单、deliverableItems 风格对象等）按映射字段合成同一形态，itemData
// 保留原始记录，避免前端按记录键（@aras.id/keyed_name 等）取不到值。
type generatedDeliverableRaw struct {
	Label        string          `json:"label,omitempty"`
	ItemID       string          `json:"itemId,omitempty"`
	ItemData     json.RawMessage `json:"itemData,omitempty"`
	ItemTypeID   string          `json:"itemTypeId,omitempty"`
	ItemTypeName string          `json:"itemTypeName,omitempty"`
}

// buildDeliverableRaw 把产出行来源统一成额外资讯包装结构：
//   - 来源本身已是包装（含 itemId 或 itemData 键）时原样保留，不重复包一层；
//   - 裸记录按已映射的 label/itemId/itemTypeId/itemTypeName 合成包装，
//     itemData 放原始记录。
//
// 上游已保证有物件 ID 才会生成产出行，这里只做形态归一。
func buildDeliverableRaw(raw json.RawMessage, f generatedDeliverableFields) json.RawMessage {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err == nil {
		_, hasItemData := obj["itemData"]
		_, hasItemID := obj["itemId"]
		if hasItemData || hasItemID {
			return raw
		}
	}
	wrapper := generatedDeliverableRaw{
		Label:        string(f.displayName()),
		ItemID:       string(f.relatedID()),
		ItemData:     raw,
		ItemTypeID:   string(f.relatedTypeID()),
		ItemTypeName: string(f.relatedType()),
	}
	b, err := json.Marshal(wrapper)
	if err != nil {
		return raw
	}
	return b
}

// appendDeliverableElements 把数组载荷展开为逐元素；单对象（或无法解析为
// 数组的载荷）按单个元素追加。空载荷不追加。
func appendDeliverableElements(dst []json.RawMessage, raw json.RawMessage) []json.RawMessage {
	if !rawPayloadPresent(raw) {
		return dst
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err == nil {
		return append(dst, elems...)
	}
	return append(dst, raw)
}

// appendPageItemElements 追加当前页面记录，并解包 singleData 页面数据框的
// {"masterItem": ...} 包装（前端把当前记录放在 masterItem 下，真实记录才是
// 产出行的来源）。包装值可能是对象、数组或再一层包装，递归展开；非包装载荷
// 按普通元素处理。
func appendPageItemElements(dst []json.RawMessage, raw json.RawMessage) []json.RawMessage {
	if !rawPayloadPresent(raw) {
		return dst
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil {
		elems = []json.RawMessage{raw}
	}
	for _, elem := range elems {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(elem, &obj); err == nil {
			if wrapped, ok := dataFrameKey(obj, "masterItem"); ok && rawPayloadPresent(wrapped) {
				dst = appendPageItemElements(dst, wrapped)
				continue
			}
		}
		dst = append(dst, elem)
	}
	return dst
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
