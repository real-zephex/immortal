package utils

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"net/http"
	"net/url"
	"syscall"

	"github.com/openai/openai-go/v3"
)

const (
	maxOutputSize = 100 * 1024
	WEB_BASE      = "https://s.jina.ai"
	URL_BASE      = "https://r.jina.ai"
)

var (
	httpClient = &http.Client{
		Timeout: 30 * time.Second,
	}
	// Overridable in tests.
	webSearchBaseURL = WEB_BASE
	urlFetchBaseURL  = URL_BASE
	bashTimeout      = 30 * time.Second
)

func ExecuteTool(toolName string, args map[string]any) (string, error) {
	return ExecuteToolContext(context.Background(), toolName, args)
}

func ExecuteToolContext(ctx context.Context, toolName string, args map[string]any) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	DebugPrint(
		"Executing tool: %s with args: %v\n", toolName, args,
	)
	switch toolName {
	case "bash_tool":
		return executeBash(ctx, args)
	case "spawn_agents":
		return executeSpawnAgents(ctx, args)
	case "send_document_over_telegram":
		return executeSendDocument(ctx, args)
	case "send_image_over_telegram":
		return executeSendImage(ctx, args)
	case "web_search":
		return webSearch(ctx, args)
	case "url_fetch":
		return urlSearch(ctx, args)
	case "mail":
		return executeMailHandler(ctx, args)
	case "schedule_task":
		return executeScheduleTask(ctx, args)
	case "cancel_task":
		return executeCancelTask(ctx, args)
	case "list_scheduled_tasks":
		return executeListTasks(ctx, args)
	case "local_schedule_task":
		return executeLocalScheduleTask(args)
	case "local_cancel_task":
		return executeLocalCancelTask(args)
	case "local_list_scheduled_tasks":
		return executeLocalListTasks(args)
	case "memory_add":
		return executeMemoryAdd(ctx, args)
	case "memory_view":
		return executeMemoryView(ctx, args)
	case "memory_update":
		return executeMemoryUpdate(ctx, args)
	case "memory_delete":
		return executeMemoryDelete(ctx, args)
	default:
		return "", fmt.Errorf("unknown tool: %s", toolName)
	}
}

func getJinaKey() (string, error) {
	key, exists := os.LookupEnv("JINA_API_KEY")
	if !exists {
		return "", fmt.Errorf("[ERROR] JINA_API_KEY not set")
	}
	return key, nil
}

func webSearch(ctx context.Context, args map[string]any) (string, error) {
	topic, _ := args["topic"].(string)
	if topic == "" {
		return "", fmt.Errorf("[ERROR] Please provide a topic for the web search")
	}

	TOKEN, err := getJinaKey()
	if err != nil {
		return "", fmt.Errorf("[ERROR] Failed to get Jina API key: %w", err)
	}

	parseUrl, err := url.Parse(webSearchBaseURL)
	if err != nil {
		return "", fmt.Errorf("[ERROR] Failed to parse web base URL: %w", err)
	}

	query := parseUrl.Query()
	query.Set("q", topic)
	parseUrl.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parseUrl.String(), nil)
	if err != nil {
		return "", fmt.Errorf("[ERROR] Failed to create request: %w", err)
	}
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", TOKEN))

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("[ERROR] Failed to execute web search: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOutputSize+1))
	if err != nil {
		return "", fmt.Errorf("[ERROR] Failed to read response body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("[ERROR] Web search failed with status %s: %s", resp.Status, truncateForUI(string(body), 300))
	}

	if len(body) > maxOutputSize {
		return string(body[:maxOutputSize]) + "\n... (truncated)", nil
	}
	return string(body), nil
}

func urlSearch(ctx context.Context, args map[string]any) (string, error) {
	rawURL, _ := args["url"].(string)
	if rawURL == "" {
		return "", fmt.Errorf("[ERROR] Please provide a URL for the search")
	}

	TOKEN, err := getJinaKey()
	if err != nil {
		return "", fmt.Errorf("[ERROR] Failed to get Jina API key: %w", err)
	}

	finalUrl := fmt.Sprintf("%s/%s", strings.TrimRight(urlFetchBaseURL, "/"), rawURL)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, finalUrl, nil)
	if err != nil {
		return "", fmt.Errorf("[ERROR] Failed to create request: %w", err)
	}
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", TOKEN))
	req.Header.Set("X-Retain-Images", "none")
	req.Header.Set("X-Return-Format", "text")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("[ERROR] Failed to execute URL search: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOutputSize+1))
	if err != nil {
		return "", fmt.Errorf("[ERROR] Failed to read response body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("[ERROR] URL fetch failed with status %s: %s", resp.Status, truncateForUI(string(body), 300))
	}

	if len(body) > maxOutputSize {
		return string(body[:maxOutputSize]) + "\n... (truncated)", nil
	}
	return string(body), nil
}

// nonInteractiveEnv returns os.Environ() with the given keys replaced, so
// subprocesses fail fast instead of trying to prompt on a terminal.
func nonInteractiveEnv(overrides map[string]string) []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+len(overrides))
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		if _, ok := overrides[key]; ok {
			continue
		}
		out = append(out, kv)
	}
	for key, value := range overrides {
		out = append(out, key+"="+value)
	}
	return out
}

func executeBash(ctx context.Context, args map[string]any) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	command, _ := args["command"].(string)
	reason, _ := args["reason"].(string)

	if reason == "" || command == "" {
		return "", fmt.Errorf("[ERROR] Please make sure you are passing both the reason and command for this tool")
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, bashTimeout)
	defer cancel()

	cmd := exec.CommandContext(timeoutCtx, "bash", "-c", command)
	// Setsid puts the command in a new session with no controlling terminal,
	// so programs cannot open /dev/tty to prompt for passwords or draw over
	// the TUI. It also creates a new process group (pgid == pid), so the
	// cancellation/timeout kill below reaches every descendant.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = 2 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.Stdin = nil
	cmd.Env = nonInteractiveEnv(map[string]string{
		"TERM":                "dumb",
		"DEBIAN_FRONTEND":     "noninteractive",
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_PAGER":           "cat",
		"PAGER":               "cat",
		"SSH_ASKPASS_REQUIRE": "never",
	})

	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return "", fmt.Errorf("[ERROR] failed to create stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		stdoutR.Close()
		stdoutW.Close()
		return "", fmt.Errorf("[ERROR] failed to create stderr pipe: %w", err)
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	if err := cmd.Start(); err != nil {
		stdoutR.Close()
		stdoutW.Close()
		stderrR.Close()
		stderrW.Close()
		return "", fmt.Errorf("[ERROR] failed to start command: %w", err)
	}

	// Close our copy of write ends so reads below get EOF when process exits
	stdoutW.Close()
	stderrW.Close()

	// Drain stdout and stderr concurrently so neither pipe can fill and
	// deadlock the child while we are waiting on the other stream.
	var stdoutBuf, stderrBuf bytes.Buffer
	var copyWg sync.WaitGroup
	copyWg.Add(2)
	go func() {
		defer copyWg.Done()
		_, _ = io.Copy(&stdoutBuf, stdoutR)
	}()
	go func() {
		defer copyWg.Done()
		_, _ = io.Copy(&stderrBuf, stderrR)
	}()

	waitErr := cmd.Wait()
	cancelled := ctx.Err() != nil
	timedOut := !cancelled && timeoutCtx.Err() != nil

	// Force-close read ends to unblock io.Copy if a descendant kept them open
	stdoutR.Close()
	stderrR.Close()
	copyWg.Wait()

	output := stdoutBuf.String()
	if stderrOut := stderrBuf.String(); stderrOut != "" {
		if output != "" && !strings.HasSuffix(output, "\n") {
			output += "\n"
		}
		output += stderrOut
	}

	if waitErr != nil {
		if output != "" && !strings.HasSuffix(output, "\n") {
			output += "\n"
		}
		switch {
		case cancelled:
			output += "--- cancelled"
		case timedOut:
			output += fmt.Sprintf("--- timed out after %s", bashTimeout)
		default:
			output += fmt.Sprintf("--- error: %v", waitErr)
		}
	}

	if len(output) > maxOutputSize {
		output = output[:maxOutputSize] + "\n... (truncated)"
	}

	if cancelled {
		return output, ctx.Err()
	}
	return output, nil
}

func executeSpawnAgents(ctx context.Context, args map[string]any) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	subAgentsRaw, ok := args["sub_agents"].([]any)
	if !ok {
		return "", fmt.Errorf("[ERROR] sub_agents must be an array")
	}

	type subAgentTask struct {
		ID   int
		Task string
	}

	var tasks []subAgentTask
	for _, raw := range subAgentsRaw {
		agent, ok := raw.(map[string]any)
		if !ok {
			return "", fmt.Errorf("[ERROR] each sub_agent must be an object")
		}
		idFloat, ok := agent["id"].(float64)
		if !ok {
			return "", fmt.Errorf("[ERROR] each sub_agent must have a numeric id")
		}
		task, ok := agent["task"].(string)
		if !ok {
			return "", fmt.Errorf("[ERROR] each sub_agent must have a string task")
		}
		tasks = append(tasks, subAgentTask{ID: int(idFloat), Task: task})
	}

	if len(tasks) == 0 {
		return "", fmt.Errorf("[ERROR] must provide at least one sub-agent")
	}

	results := make(map[int]string)
	var mu sync.Mutex
	var wg sync.WaitGroup

	DebugPrint("[spawn_agents] launching %d sub-agents\n", len(tasks))

	for _, t := range tasks {
		if ctx.Err() != nil {
			mu.Lock()
			results[t.ID] = fmt.Sprintf("[Agent %d CANCELLED]", t.ID)
			mu.Unlock()
			continue
		}
		wg.Add(1)
		go func(t subAgentTask) {
			defer wg.Done()

			DebugPrint("[spawn_agents] agent %d starting: %s\n", t.ID, t.Task)

			subMessages := []openai.ChatCompletionMessageParamUnion{
				openai.SystemMessage(SubAgentSystemPrompt),
				openai.UserMessage(t.Task),
			}

			output, err := runModelLoop(ctx, &subMessages, subAgentTools, nil)

			mu.Lock()
			if ctx.Err() != nil {
				results[t.ID] = fmt.Sprintf("[Agent %d CANCELLED]", t.ID)
				DebugPrint("[spawn_agents] agent %d cancelled\n", t.ID)
			} else if err != nil {
				results[t.ID] = fmt.Sprintf("[Agent %d FAILED]: %v", t.ID, err)
				DebugPrint("[spawn_agents] agent %d finished: FAILED (%v)\n", t.ID, err)
			} else if output == "" {
				results[t.ID] = fmt.Sprintf("[Agent %d FAILED]: sub-agent returned empty response", t.ID)
				DebugPrint("[spawn_agents] agent %d finished: FAILED (empty response)\n", t.ID)
			} else {
				results[t.ID] = fmt.Sprintf("[Agent %d]: %s", t.ID, output)
				DebugPrint("[spawn_agents] agent %d finished: OK (%d chars)\n", t.ID, len(output))
			}
			mu.Unlock()
		}(t)
	}

	wg.Wait()

	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	DebugPrint("[spawn_agents] all %d sub-agents completed\n", len(tasks))

	out := make([]string, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, results[t.ID])
	}
	return strings.Join(out, "\n"), nil
}

func executeSendDocument(ctx context.Context, args map[string]any) (string, error) {
	filepath, ok := args["filepath"].(string)
	if !ok || strings.TrimSpace(filepath) == "" {
		return "", fmt.Errorf("filepath must be a non-empty string")
	}

	chatID := GetTelegramChatID(ctx)
	if chatID <= 0 {
		return "", fmt.Errorf("telegram chat id is not set - this tool only works when communicating over Telegram")
	}

	if err := sendDocument(chatID, filepath); err != nil {
		return "", fmt.Errorf("failed to send document: %v", err)
	}

	return fmt.Sprintf("Successfully sent document to Telegram: %s", filepath), nil
}

func executeSendImage(ctx context.Context, args map[string]any) (string, error) {
	filepath, ok := args["filepath"].(string)
	if !ok || strings.TrimSpace(filepath) == "" {
		return "", fmt.Errorf("filepath must be a non-empty string")
	}

	chatID := GetTelegramChatID(ctx)
	if chatID <= 0 {
		return "", fmt.Errorf("telegram chat id is not set - this tool only works when communicating over Telegram")
	}

	if err := sendImage(chatID, filepath); err != nil {
		return "", fmt.Errorf("failed to send image: %v", err)
	}

	return fmt.Sprintf("Successfully sent image to Telegram: %s", filepath), nil
}

func executeMailHandler(ctx context.Context, args map[string]any) (string, error) {
	req, err := parseMailRequest(args)
	if err != nil {
		return "", err
	}

	res := executeMail(ctx, req)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	response := res.toToolResponse()

	data, err := json.Marshal(response)
	if err != nil {
		return "", fmt.Errorf("failed to marshal mail response: %v", err)
	}

	return string(data), nil
}

func executeScheduleTask(ctx context.Context, args map[string]any) (string, error) {
	task, _ := args["task"].(string)
	intervalStr, _ := args["interval"].(string)
	repeat, _ := args["repeat"].(bool)

	if task == "" || intervalStr == "" {
		return "", fmt.Errorf("task and interval are required")
	}

	chatID := GetTelegramChatID(ctx)
	if chatID <= 0 {
		return "", fmt.Errorf("telegram chat id is not set")
	}

	interval, err := parseInterval(intervalStr)
	if err != nil {
		return "", fmt.Errorf("invalid interval '%s': %v", intervalStr, err)
	}

	channelKey := TelegramChannel(chatID)
	id := AddTask(channelKey, chatID, task, interval, repeat)
	if id == "" {
		return "", fmt.Errorf("scheduler not initialized")
	}

	repeatStr := "one-shot"
	if repeat {
		repeatStr = "repeating every " + interval.String()
	}

	return fmt.Sprintf("Task scheduled [%s]: %s (%s)", id, task, repeatStr), nil
}

func executeCancelTask(_ context.Context, args map[string]any) (string, error) {
	taskID, _ := args["task_id"].(string)
	if taskID == "" {
		return "", fmt.Errorf("task_id is required")
	}

	if err := CancelTask(taskID); err != nil {
		return "", err
	}

	return fmt.Sprintf("Task %s cancelled.", taskID), nil
}

func executeListTasks(ctx context.Context, _ map[string]any) (string, error) {
	chatID := GetTelegramChatID(ctx)
	if chatID <= 0 {
		return "", fmt.Errorf("telegram chat id is not set")
	}
	channelKey := TelegramChannel(chatID)
	tasks := ListTasks(channelKey)
	return formatTaskList(tasks), nil
}

func executeLocalScheduleTask(args map[string]any) (string, error) {
	task, _ := args["task"].(string)
	intervalStr, _ := args["interval"].(string)
	repeat, _ := args["repeat"].(bool)

	if task == "" || intervalStr == "" {
		return "", fmt.Errorf("task and interval are required")
	}

	interval, err := parseInterval(intervalStr)
	if err != nil {
		return "", fmt.Errorf("invalid interval '%s': %v", intervalStr, err)
	}

	id := AddLocalTask(task, interval, repeat)
	if id == "" {
		return "", fmt.Errorf("local scheduler not initialized")
	}

	repeatStr := "one-shot"
	if repeat {
		repeatStr = "repeating every " + interval.String()
	}

	return fmt.Sprintf("Task scheduled [%s]: %s (%s)", id, task, repeatStr), nil
}

func executeLocalCancelTask(args map[string]any) (string, error) {
	taskID, _ := args["task_id"].(string)
	if taskID == "" {
		return "", fmt.Errorf("task_id is required")
	}

	if err := CancelLocalTask(taskID); err != nil {
		return "", err
	}

	return fmt.Sprintf("Task %s cancelled.", taskID), nil
}

func executeLocalListTasks(_ map[string]any) (string, error) {
	tasks := ListLocalTasks()
	return formatLocalTaskList(tasks), nil
}

func executeMemoryAdd(ctx context.Context, args map[string]any) (string, error) {
	content, _ := args["content"].(string)
	if strings.TrimSpace(content) == "" {
		return "", fmt.Errorf("content is required")
	}
	record, err := AddMemory(ctx, DB, content)
	if err != nil {
		return "", fmt.Errorf("failed to store memory: %w", err)
	}
	return fmt.Sprintf("Stored memory [%s]: %s", record.ID, record.Content), nil
}

func executeMemoryView(ctx context.Context, _ map[string]any) (string, error) {
	records, err := ListMemories(ctx, DB)
	if err != nil {
		return "", fmt.Errorf("failed to list memories: %w", err)
	}
	if len(records) == 0 {
		return "No memories stored.", nil
	}
	var b strings.Builder
	for _, r := range records {
		b.WriteString(fmt.Sprintf("[%s] %s\n", r.ID, r.Content))
	}
	return b.String(), nil
}

func executeMemoryUpdate(ctx context.Context, args map[string]any) (string, error) {
	id, _ := args["memory_id"].(string)
	content, _ := args["content"].(string)
	if id == "" || strings.TrimSpace(content) == "" {
		return "", fmt.Errorf("memory_id and content are required")
	}
	if err := UpdateMemory(ctx, DB, id, content); err != nil {
		return "", fmt.Errorf("failed to update memory: %w", err)
	}
	return fmt.Sprintf("Memory %s updated.", id), nil
}

func executeMemoryDelete(ctx context.Context, args map[string]any) (string, error) {
	id, _ := args["memory_id"].(string)
	if id == "" {
		return "", fmt.Errorf("memory_id is required")
	}
	if err := DeleteMemory(ctx, DB, id); err != nil {
		return "", fmt.Errorf("failed to delete memory: %w", err)
	}
	return fmt.Sprintf("Memory %s deleted.", id), nil
}
