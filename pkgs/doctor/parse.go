package main

import (
	"bufio"
	"fmt"
	"strings"
)

type keyValue struct {
	Value string
	Line  int
}

type scheduleEntry struct {
	Line     int
	Cron     string
	Timezone string
}

type jobDef struct {
	ID                string
	Line              int
	Uses              string
	UsesLine          int
	Environment       string
	EnvironmentLine   int
	HasConcurrency    bool
	HasPermissions    bool
	PermissionsScalar string
	Permissions       map[string]string
	With              map[string]keyValue
	Secrets           map[string]keyValue
	SecretsInherit    bool
}

type workflowDoc struct {
	File              string
	Triggers          map[string]int
	Schedules         []scheduleEntry
	HasConcurrency    bool
	HasPermissions    bool
	PermissionsScalar string
	Permissions       map[string]string
	Jobs              []*jobDef
}

// stripYAMLComment removes a trailing YAML comment outside single or double quotes.
func stripYAMLComment(s string) string {
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '#':
			if !inSingle && !inDouble && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
				return strings.TrimSpace(s[:i])
			}
		}
	}
	return strings.TrimSpace(s)
}

func unquoteYAML(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func splitYAMLKeyValue(line string) (key, val string, ok bool) {
	inSingle := false
	inDouble := false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case ':':
			if !inSingle && !inDouble && (i+1 == len(line) || line[i+1] == ' ' || line[i+1] == '\t') {
				return strings.TrimSpace(line[:i]), strings.TrimSpace(line[i+1:]), true
			}
		}
	}
	return "", "", false
}

func isBlockScalar(val string) bool {
	switch val {
	case "|", "|-", "|+", ">", ">-", ">+":
		return true
	default:
		return false
	}
}

func parseFlowList(val string) []string {
	inner := strings.TrimSpace(val)
	if !strings.HasPrefix(inner, "[") || !strings.HasSuffix(inner, "]") {
		return nil
	}
	inner = strings.TrimSpace(inner[1 : len(inner)-1])
	if inner == "" {
		return nil
	}
	var items []string
	for part := range strings.SplitSeq(inner, ",") {
		item := unquoteYAML(part)
		if item != "" {
			items = append(items, item)
		}
	}
	return items
}

func parseWorkflow(file, content string) (*workflowDoc, error) {
	doc := &workflowDoc{
		File:        file,
		Triggers:    make(map[string]int),
		Permissions: make(map[string]string),
	}

	scanner := bufio.NewScanner(strings.NewReader(content))
	// Support long single-line commands in caller workflows.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	const (
		topNone = iota
		topOn
		topPermissions
		topJobs
	)
	const (
		jobSubNone = iota
		jobSubEnvironment
		jobSubPermissions
		jobSubWith
		jobSubSecrets
	)

	topSection := topNone
	onTriggerIndent := -1
	inSchedule := false
	scheduleIndent := -1
	scheduleItemIndent := -1

	jobIndent := -1
	jobPropIndent := -1
	jobSubSection := jobSubNone
	jobSubIndent := -1
	var currentJob *jobDef

	blockScalarIndent := -1

	lineNum := 0
	for scanner.Scan() {
		lineNum++
		raw := scanner.Text()
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		indent := len(raw) - len(strings.TrimLeft(raw, " "))
		if blockScalarIndent >= 0 {
			if indent > blockScalarIndent {
				continue
			}
			blockScalarIndent = -1
		}

		line := stripYAMLComment(trimmed)
		if line == "" {
			continue
		}

		if indent == 0 {
			topSection = topNone
			inSchedule = false
			onTriggerIndent = -1
			jobSubSection = jobSubNone
			jobSubIndent = -1

			key, val, ok := splitYAMLKeyValue(line)
			if !ok {
				continue
			}
			if isBlockScalar(val) {
				blockScalarIndent = indent
				continue
			}
			switch key {
			case "on":
				if val == "" {
					topSection = topOn
				} else if items := parseFlowList(val); len(items) > 0 {
					for _, item := range items {
						doc.Triggers[item] = lineNum
					}
				} else {
					doc.Triggers[unquoteYAML(val)] = lineNum
				}
			case "permissions":
				doc.HasPermissions = true
				if val == "" {
					topSection = topPermissions
				} else {
					doc.PermissionsScalar = unquoteYAML(val)
				}
			case "concurrency":
				doc.HasConcurrency = true
			case "jobs":
				topSection = topJobs
			}
			continue
		}

		switch topSection {
		case topOn:
			if onTriggerIndent < 0 {
				onTriggerIndent = indent
			}
			if indent == onTriggerIndent {
				inSchedule = false
				scheduleIndent = -1
				scheduleItemIndent = -1

				if after, ok := strings.CutPrefix(line, "- "); ok {
					trig := unquoteYAML(after)
					if trig != "" {
						doc.Triggers[trig] = lineNum
					}
					continue
				}

				key, val, ok := splitYAMLKeyValue(line)
				if !ok {
					continue
				}
				doc.Triggers[key] = lineNum
				if key == "schedule" {
					inSchedule = true
					scheduleIndent = indent
				} else if isBlockScalar(val) {
					blockScalarIndent = indent
				}
				continue
			}

			if inSchedule && indent > scheduleIndent {
				if after, isItem := strings.CutPrefix(line, "- "); isItem {
					scheduleItemIndent = indent
					entry := scheduleEntry{Line: lineNum}
					if key, val, ok := splitYAMLKeyValue(after); ok {
						switch key {
						case "cron":
							entry.Cron = unquoteYAML(val)
						case "timezone":
							entry.Timezone = unquoteYAML(val)
						}
					}
					doc.Schedules = append(doc.Schedules, entry)
					continue
				}
				if len(doc.Schedules) > 0 && indent > scheduleItemIndent {
					if key, val, ok := splitYAMLKeyValue(line); ok {
						last := &doc.Schedules[len(doc.Schedules)-1]
						switch key {
						case "cron":
							last.Cron = unquoteYAML(val)
						case "timezone":
							last.Timezone = unquoteYAML(val)
						}
					}
				}
			}

		case topPermissions:
			key, val, ok := splitYAMLKeyValue(line)
			if ok && val != "" {
				doc.Permissions[key] = unquoteYAML(val)
			}

		case topJobs:
			if jobIndent < 0 {
				jobIndent = indent
			}
			if indent == jobIndent {
				key, _, ok := splitYAMLKeyValue(line)
				if !ok {
					continue
				}
				currentJob = &jobDef{
					ID:          key,
					Line:        lineNum,
					Permissions: make(map[string]string),
					With:        make(map[string]keyValue),
					Secrets:     make(map[string]keyValue),
				}
				doc.Jobs = append(doc.Jobs, currentJob)
				jobPropIndent = -1
				jobSubSection = jobSubNone
				jobSubIndent = -1
				continue
			}

			if currentJob == nil || indent < jobIndent {
				continue
			}

			if jobPropIndent < 0 {
				jobPropIndent = indent
			}

			if indent == jobPropIndent {
				jobSubSection = jobSubNone
				jobSubIndent = -1

				key, val, ok := splitYAMLKeyValue(line)
				if !ok {
					continue
				}
				switch key {
				case "uses":
					currentJob.Uses = unquoteYAML(val)
					currentJob.UsesLine = lineNum
				case "environment":
					currentJob.EnvironmentLine = lineNum
					if val == "" {
						jobSubSection = jobSubEnvironment
					} else {
						currentJob.Environment = unquoteYAML(val)
					}
				case "concurrency":
					currentJob.HasConcurrency = true
				case "permissions":
					currentJob.HasPermissions = true
					if val == "" {
						jobSubSection = jobSubPermissions
					} else {
						currentJob.PermissionsScalar = unquoteYAML(val)
					}
				case "with":
					if val == "" {
						jobSubSection = jobSubWith
					}
				case "secrets":
					if val == "" {
						jobSubSection = jobSubSecrets
					} else if unquoteYAML(val) == "inherit" {
						currentJob.SecretsInherit = true
					}
				default:
					if isBlockScalar(val) {
						blockScalarIndent = indent
					}
				}
				continue
			}

			if indent > jobPropIndent && jobSubSection != jobSubNone {
				if jobSubIndent < 0 {
					jobSubIndent = indent
				}
				if indent != jobSubIndent {
					continue
				}
				key, val, ok := splitYAMLKeyValue(line)
				if !ok {
					continue
				}
				if isBlockScalar(val) {
					blockScalarIndent = indent
					val = "<multiline>"
				}
				switch jobSubSection {
				case jobSubEnvironment:
					if key == "name" {
						currentJob.Environment = unquoteYAML(val)
						currentJob.EnvironmentLine = lineNum
					}
				case jobSubPermissions:
					currentJob.Permissions[key] = unquoteYAML(val)
				case jobSubWith:
					currentJob.With[key] = keyValue{Value: unquoteYAML(val), Line: lineNum}
				case jobSubSecrets:
					currentJob.Secrets[key] = keyValue{Value: unquoteYAML(val), Line: lineNum}
				}
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", file, err)
	}

	return doc, nil
}
