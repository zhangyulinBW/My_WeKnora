package aichat

// 本文件实现项目签审的机器规则硬校验（协议文档 3 §6）：
//   - validateProjectApprovalDrafts：结构卡控。违反时触发一次纠正重试，仍违反
//     则终止并报 PROJECT_APPROVAL_DRAFT_ERROR，绝不发出绑错任务、含无效 ID
//     或清空区块的草案。
//   - 区块「未提及即保留」的合并语义由 mergeProjectApprovalForm 实现
//     （project_approval.go）；这里只校验模型明确输出的内容。
//   - 工作产出（deliverables）不出现在模型输出结构中，后端始终保留基线数组，
//     因此无产出相关校验。
//
// 行身份、日期等字段使用 flexibleString 等容错类型（见 project_approval_types.go），
// 比较前统一转为字符串，兼容前端多种编码。

import (
	"fmt"
	"regexp"
	"strings"
)

// projectDatePattern 是 actualStart/dateFrom/dateTo/date 的 YYYY-MM-DD 格式。
var projectDatePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// validateProjectApprovalDrafts 对模型产出的草案做结构卡控（文档 3 §6）：
// 每份草案的绑定（activityId + reporterIdentityId）必须与某个已添加任务一致且
// 同一任务最多一份；必须存在该任务匹配的回报配置；必须携带完整 form；form
// 内的 ID 集合与行身份、日期格式与必填规则按区块逐项校验。返回违约说明，
// 空切片表示通过。不能为解决结构错误编造活动、回报人或关系 ID。
func validateProjectApprovalDrafts(drafts []projectApprovalModelDraft, tasks *projectTaskSet) []string {
	var issues []string
	if len(drafts) == 0 {
		return issues
	}
	if tasks.empty() {
		return []string{"当前没有已添加的项目任务，不能生成可操作草案，drafts 必须为空数组"}
	}
	seen := make(map[projectTaskKey]int, len(drafts))
	for i, d := range drafts {
		key := projectTaskKey{activityID: d.ActivityID, reporterIdentityID: d.ReporterIdentityID}
		if prev, dup := seen[key]; dup {
			issues = append(issues, fmt.Sprintf("drafts[%d]：与 drafts[%d] 绑定同一活动+回报人，同一任务最多一份草案", i, prev))
			continue
		}
		seen[key] = i
		task := tasks.lookup(d.ActivityID, d.ReporterIdentityID)
		if task == nil {
			issues = append(issues, fmt.Sprintf("drafts[%d]：activityId/reporterIdentityId 不属于本次已添加的任务", i))
			continue
		}
		if task.cfg == nil {
			issues = append(issues, fmt.Sprintf("drafts[%d]：缺少与该活动+回报人匹配的回报配置（approvalConfig）", i))
			continue
		}
		if d.Form == nil {
			issues = append(issues, fmt.Sprintf("drafts[%d]：缺少完整 form", i))
			continue
		}
		issues = append(issues, validateProjectApprovalModelForm(d.Form, task, i)...)
	}
	return issues
}

// validateProjectApprovalModelForm 校验一份模型输出表单的区块内容。区块键为
// null（未提及）时不做校验（后端保留基线）；明确输出的区块必须满足结构规则。
func validateProjectApprovalModelForm(form *projectApprovalModelForm, task *projectTaskContext, idx int) []string {
	var issues []string
	prefix := fmt.Sprintf("drafts[%d].form", idx)

	if form.ActualStart != nil && *form.ActualStart != "" && !projectDatePattern.MatchString(strings.TrimSpace(string(*form.ActualStart))) {
		issues = append(issues, fmt.Sprintf("%s.actualStart：%q 不是 YYYY-MM-DD 日期", prefix, *form.ActualStart))
	}
	if form.PercentComplete != nil && (*form.PercentComplete < 0 || *form.PercentComplete > 100) {
		issues = append(issues, fmt.Sprintf("%s.percentComplete：%d 超出 0—100 范围", prefix, *form.PercentComplete))
	}
	for _, id := range form.CheckedTaskIDs {
		if !containsProjectTaskID(task.cfg.Tasks, id) {
			issues = append(issues, fmt.Sprintf("%s.checkedTaskIds：%q 不是本任务配置中的真实任务 ID", prefix, id))
		}
	}

	// 工作任务：只允许修改已有任务，不得遗漏、增删或改绑任务定义。
	if form.Tasks != nil {
		if len(form.Tasks) == 0 && len(task.cfg.Tasks) > 0 {
			issues = append(issues, fmt.Sprintf("%s.tasks：不能清空，必须完整保留本任务的全部工作任务", prefix))
		} else {
			issues = append(issues, validateProjectTaskRows(form.Tasks, task.cfg.Tasks, prefix)...)
		}
	}

	baseline := projectTaskInputForm(task)
	issues = append(issues, validateProjectRecordRows(form.Records, baselineRecordIDs(baseline), prefix)...)
	issues = append(issues, validateProjectCommentRows(form.Comments, baselineCommentIDs(baseline), prefix)...)
	return issues
}

// validateProjectTaskRows 校验工作任务行：行 ID 必须是配置中的真实任务 ID，
// 且与配置集合一一对应（不遗漏、不重复、不多出）。
func validateProjectTaskRows(rows []ProjectTaskRow, cfgTasks []ProjectTaskConfigEntry, prefix string) []string {
	var issues []string
	counts := make(map[string]int, len(rows))
	for i, row := range rows {
		id := string(row.ID)
		if !containsProjectTaskID(cfgTasks, id) {
			issues = append(issues, fmt.Sprintf("%s.tasks[%d].id：%q 不是本任务配置中的真实任务 ID", prefix, i, id))
			continue
		}
		counts[id]++
		if counts[id] > 1 {
			issues = append(issues, fmt.Sprintf("%s.tasks[%d]：任务 ID %q 重复出现", prefix, i, id))
		}
	}
	for _, cfg := range cfgTasks {
		if counts[string(cfg.ID)] != 1 {
			issues = append(issues, fmt.Sprintf("%s.tasks：配置任务 %q 缺失（工作任务必须完整保留，不得增删）", prefix, cfg.ID))
		}
	}
	return issues
}

// validateProjectRecordRows 校验工作记录行：既有行 ID 必须属于输入基线（id
// 非空），新增行 id 为空且必须携带非空 clientId 与 add 标记；clientId 不重复；
// 新增/修改行日期与工时必填、结束不早于开始；明确输出空数组不能清空基线。
func validateProjectRecordRows(rows []ProjectRecordRow, baselineIDs map[string]struct{}, prefix string) []string {
	var issues []string
	if rows == nil {
		return issues
	}
	if len(rows) == 0 && len(baselineIDs) > 0 {
		return []string{fmt.Sprintf("%s.records：不能清空，删除已有记录必须保留原值并标记 delete", prefix)}
	}
	seenClient := make(map[string]int, len(rows))
	for i, row := range rows {
		p := fmt.Sprintf("%s.records[%d]", prefix, i)
		if row.ID == "" {
			if row.ClientID == "" {
				issues = append(issues, fmt.Sprintf("%s：新增行 clientId 不能为空", p))
			}
			if row.Action != "add" {
				issues = append(issues, fmt.Sprintf("%s：新增行 action 必须为 add", p))
			}
			if row.OwnerIdentityID == "" {
				issues = append(issues, fmt.Sprintf("%s：新增行缺少 ownerIdentityId（当前回报人）", p))
			}
		} else if _, ok := baselineIDs[string(row.ID)]; !ok {
			issues = append(issues, fmt.Sprintf("%s：记录 ID %q 不在本笔输入基线中（未知关系）", p, row.ID))
		}
		if row.ClientID != "" {
			cid := string(row.ClientID)
			if prev, dup := seenClient[cid]; dup {
				issues = append(issues, fmt.Sprintf("%s：clientId %q 与 records[%d] 重复", p, cid, prev))
			} else {
				seenClient[cid] = i
			}
		}
		switch row.Action {
		case "add", "update":
			if row.DateFrom == "" || row.DateTo == "" {
				issues = append(issues, fmt.Sprintf("%s：新增/修改行的日期必填", p))
			} else if row.DateTo < row.DateFrom {
				issues = append(issues, fmt.Sprintf("%s：结束日期早于开始日期", p))
			}
			if row.Hours <= 0 {
				issues = append(issues, fmt.Sprintf("%s：新增/修改行的工时必填且大于 0", p))
			}
		}
	}
	return issues
}

// validateProjectCommentRows 校验工作说明行：行身份规则与工作记录一致；
// 新增/修改行日期与内容必填；明确输出空数组不能清空基线。
func validateProjectCommentRows(rows []ProjectCommentRow, baselineIDs map[string]struct{}, prefix string) []string {
	var issues []string
	if rows == nil {
		return issues
	}
	if len(rows) == 0 && len(baselineIDs) > 0 {
		return []string{fmt.Sprintf("%s.comments：不能清空，删除已有说明必须保留原值并标记 delete", prefix)}
	}
	seenClient := make(map[string]int, len(rows))
	for i, row := range rows {
		p := fmt.Sprintf("%s.comments[%d]", prefix, i)
		if row.ID == "" {
			if row.ClientID == "" {
				issues = append(issues, fmt.Sprintf("%s：新增行 clientId 不能为空", p))
			}
			if row.Action != "add" {
				issues = append(issues, fmt.Sprintf("%s：新增行 action 必须为 add", p))
			}
			if row.OwnerIdentityID == "" {
				issues = append(issues, fmt.Sprintf("%s：新增行缺少 ownerIdentityId（当前回报人）", p))
			}
		} else if _, ok := baselineIDs[string(row.ID)]; !ok {
			issues = append(issues, fmt.Sprintf("%s：说明 ID %q 不在本笔输入基线中（未知关系）", p, row.ID))
		}
		if row.ClientID != "" {
			cid := string(row.ClientID)
			if prev, dup := seenClient[cid]; dup {
				issues = append(issues, fmt.Sprintf("%s：clientId %q 与 comments[%d] 重复", p, cid, prev))
			} else {
				seenClient[cid] = i
			}
		}
		switch row.Action {
		case "add", "update":
			if row.Date == "" || !projectDatePattern.MatchString(string(row.Date)) {
				issues = append(issues, fmt.Sprintf("%s：新增/修改行的日期必填且为 YYYY-MM-DD", p))
			}
			if strings.TrimSpace(row.Text) == "" {
				issues = append(issues, fmt.Sprintf("%s：新增/修改行的说明内容必填", p))
			}
		}
	}
	return issues
}

// baselineRecordIDs 返回输入基线中工作记录的关系 ID 集合（既有行身份）。
func baselineRecordIDs(form *ProjectApprovalForm) map[string]struct{} {
	ids := make(map[string]struct{})
	if form == nil {
		return ids
	}
	for _, row := range form.Records {
		if row.ID != "" {
			ids[string(row.ID)] = struct{}{}
		}
	}
	return ids
}

// baselineCommentIDs 返回输入基线中工作说明的关系 ID 集合（既有行身份）。
func baselineCommentIDs(form *ProjectApprovalForm) map[string]struct{} {
	ids := make(map[string]struct{})
	if form == nil {
		return ids
	}
	for _, row := range form.Comments {
		if row.ID != "" {
			ids[string(row.ID)] = struct{}{}
		}
	}
	return ids
}

// containsProjectTaskID 报告任务 ID 是否属于本笔配置的工作任务定义。
func containsProjectTaskID(tasks []ProjectTaskConfigEntry, taskID string) bool {
	for i := range tasks {
		if string(tasks[i].ID) == taskID {
			return true
		}
	}
	return false
}
