package cherrypick

import (
	"crypto/md5"
	"fmt"
	tp "github.com/chasenio/norn/pkg/types"
	"github.com/olekukonko/tablewriter"
	"github.com/sirupsen/logrus"
	"strings"
	"text/template"
)

func sumMd5(s string) string {
	return fmt.Sprintf("%x", md5.Sum([]byte(s)))
}

// parseSelectedBranches parse selected branches from comment
func parseSelectedBranches(comment string) (selected []string) {
	lines := strings.Split(comment, "\n")
	for _, line := range lines {
		if strings.Contains(line, "- [x]") {
			line = strings.ReplaceAll(line, "- [x] ", "") // remove "- [x] "
			line = strings.ReplaceAll(line, " ", "")      // remove " "
			// remove enter
			line = strings.ReplaceAll(line, "\r", "")
			line = strings.ReplaceAll(line, "\n", "")

			if line == "" {
				continue
			}
			selected = append(selected, line)
		}
	}
	return selected
}

func generateTargetBranches(task *Task) []string {
	var targets []string
	var startFlag bool
	for _, branch := range task.Branches {
		// Skip branches before the 'From' branch in the list
		if branch == task.From {
			startFlag = true
			continue
		}
		if startFlag {
			targets = append(targets, branch)
		} else {
			logrus.Debugf("Skipping branch: %s, from: %s", branch, task.From)
		}
	}
	return targets
}

// EqualSlice compares two slices of strings
func EqualSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// GetCheckConflictMode returns the check conflict mode for the provider
func GetCheckConflictMode(provider tp.ProviderType) tp.CheckConflictMode {
	switch provider {
	case tp.GitHubProvider:
		return tp.WithCommand
	default:
		return tp.WithAPI
	}
}

// NewResultComment generates a formatted comment with cherry-pick results.
// The template should contain a {{ .Message }} placeholder for the result table.
//
// Parameters:
//   - templateStr: Go template string with {{ .Message }} placeholder
//   - result: Slice of TaskResult containing cherry-pick outcomes
//
// Returns:
//   - string: Formatted comment content
//   - error: Template execution error if any
func NewResultComment(templateStr string, result []*TaskResult) (string, error) {
	var resultContent strings.Builder
	var content strings.Builder
	type Msg struct {
		Message string `json:"message"`
	}
	table := tablewriter.NewWriter(&resultContent)
	table.SetHeader([]string{"Branch", "Status", "Reason"})
	table.SetAutoWrapText(false)
	for _, i := range result {
		s := fmt.Sprintf("%s %s", getStateEmoji(i.Status), i.Status)
		table.Append([]string{i.Branch, s, i.Reason})
	}
	table.SetBorders(tablewriter.Border{Left: true, Top: false, Right: true, Bottom: false})
	table.SetCenterSeparator("|")
	table.Render()

	tpl := template.Must(template.New("message").Parse(templateStr))
	data := Msg{
		Message: resultContent.String(),
	}
	err := tpl.Execute(&content, data)
	if err != nil {
		logrus.Errorf("Failed to execute NewResultComment err: %+v", err)
		return content.String(), err
	}
	return content.String(), nil
}

// NewSummaryComment generates a formatted summary comment with selectable branches.
// The template should contain a {{ .Message }} placeholder for the branch list.
//
// Parameters:
//   - templateStr: Go template string with {{ .Message }} placeholder
//   - branches: List of branch names to cherry-pick to
//
// Returns:
//   - string: Formatted comment content
//   - error: Template execution error if any
func NewSummaryComment(templateStr string, branches []string) (string, error) {
	var taskBranchLine strings.Builder
	var content strings.Builder
	type Msg struct {
		Message string `json:"message"`
	}
	for _, branch := range branches {
		taskBranchLine.WriteString("- [x] " + branch + "\n")
	}
	tpl := template.Must(template.New("message").Parse(templateStr))
	data := Msg{
		Message: taskBranchLine.String(),
	}
	err := tpl.Execute(&content, data)
	if err != nil {
		logrus.Warnf("Failed to execute template: %s \n branches: %s \n err: %+v", templateStr, branches, err)
		return content.String(), fmt.Errorf("failed to execute template: %w", err)
	}
	return content.String(), nil
}

// getStateEmoji returns the emoji for the state
func getStateEmoji(state Status) string {
	switch state {
	case SucceedStatus:
		return "✅"
	case PRCreatedStatus:
		return "🔀"
	case FailedStatus:
		return "❌"
	case PendingStatus:
		return "⏳"
	case SkipStatus:
		return "⏭️"
	default:
		return "❓"
	}
}

// parseCompletedResults parses already-completed branches (Succeed / PR Created)
// from an existing result comment table so retries skip re-picking finished branches.
func parseCompletedResults(comment string) map[string]*TaskResult {
	completed := make(map[string]*TaskResult)
	lines := strings.Split(comment, "\n")
	var lastBranch string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "|") || !strings.HasSuffix(trimmed, "|") {
			continue
		}
		parts := strings.Split(trimmed[1:len(trimmed)-1], "|")
		if len(parts) < 3 {
			continue
		}
		branch := strings.TrimSpace(parts[0])
		statusCol := strings.TrimSpace(parts[1])
		reason := strings.TrimSpace(parts[2])

		// Skip header / separator rows
		upperBranch := strings.ToUpper(branch)
		if upperBranch == "BRANCH" || (strings.Trim(branch, "-") == "" && branch != "") {
			lastBranch = ""
			continue
		}
		// Continuation line of wrapped table row
		if branch == "" && statusCol == "" {
			if lastBranch != "" && reason != "" {
				if prev, ok := completed[lastBranch]; ok {
					if prev.Reason == "" {
						prev.Reason = reason
					} else {
						prev.Reason = prev.Reason + " " + reason
					}
				}
			}
			continue
		}
		if branch == "" {
			lastBranch = ""
			continue
		}

		switch {
		case strings.Contains(statusCol, string(SucceedStatus)):
			completed[branch] = &TaskResult{Status: SucceedStatus, Branch: branch, Reason: reason}
			lastBranch = branch
		case strings.Contains(statusCol, string(PRCreatedStatus)):
			completed[branch] = &TaskResult{Status: PRCreatedStatus, Branch: branch, Reason: reason}
			lastBranch = branch
		default:
			lastBranch = ""
		}
	}
	return completed
}
