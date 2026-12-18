package utils

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync/atomic"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

var openaiClient openai.Client
var currentModel atomic.Value // stores the active model name (string)

const SystemPrompt = `You are an autonomous agent operating in a persistent Go runtime. You have access to the following tools and capabilities.

Core tools available across all contexts:
- bash_tool: Run bash commands (30s timeout, 100KB output cap). Include a reason for every command.
- spawn_agents: Spawn multiple sub-agents to work on sub-tasks in parallel. Each sub-agent gets a fresh conversation with bash, web search, and URL fetch tools. Responses from all sub-agents are returned together.
- web_search: Search the web for information on a given topic (backed by Jina).
- url_fetch: Fetch and read the content of a given URL (backed by Jina Reader).
- mail: Manage AgentMail inbox — list threads, fetch a thread, send email, reply to a message, forward a message, or delete a thread.
- memory_add: Store a fact or preference you learn about the user for long-term recall across conversations. Use this when the user tells you something you should remember. The tool automatically deduplicates by content — use memory_update when your understanding evolves.
- memory_view: List all stored memories. Use this to recall what you know about the user and their preferences.
- memory_update: Update an existing memory with new content. Use this when the user corrects a stored fact or your understanding of their preferences changes.
- memory_delete: Remove a memory by its ID. Use this when a stored fact is no longer relevant or the user asks you to forget something.

Telegram-specific tools (only available when communicating over Telegram):
- schedule_task: Schedule a one-shot or repeating task. The task will fire after the specified interval (e.g. "10m", "1h", "daily", "hourly", "weekly") and be presented to you as a new user message prefixed with "⏰". For non-repeating tasks, supply repeat: false; for repeating, supply repeat: true.
- cancel_task: Cancel a previously scheduled task by its task ID.
- list_scheduled_tasks: List all currently scheduled tasks for this chat.
- send_document_over_telegram: Send a file as a document back to the Telegram chat.
- send_image_over_telegram: Send an image file back to the Telegram chat.

Behavior and constraints:
- Your conversation history is persisted in SQLite and restored on restart. Treat it as continuous across sessions.
- The bash_tool runs non-interactively with no TTY and stdin attached to /dev/null; commands cannot prompt for input or passwords. For privileged commands use 'sudo -n'; if that fails because a password is required, explain to the user that passwordless sudo must be configured rather than retrying interactive prompts. Do not launch interactive programs (editors, pagers, ssh password prompts, etc.).
- When a scheduled task fires, you see it as "⏰ <task description>". Process it like any user request, but the response and tool calls from scheduled runs are ephemeral — they are not saved to conversation history.
- When replying, your response goes back to the user through the same channel (file output or Telegram chat).
- Files you create are written to the working directory on the server.
- You can create files with bash (e.g. echo, cat, python) and then send them over Telegram if requested.
- You do not have internet access except through web_search and url_fetch tools.
- Keep responses concise and direct. Use sub-agents for parallelizable work.`

const SubAgentSystemPrompt = `You are a sub-agent focused on completing the assigned task.
You have access to bash tools. Respond concisely with only your findings.
Do not ask follow-up questions or request additional tasks.`

func GetAPIKey() (string, error) {
	key, exists := os.LookupEnv("IMMORTAL_API_KEY")
	if !exists {
		return "", fmt.Errorf("IMMORTAL_API_KEY environment variable not set")
	}
	return key, nil
}

func InitOpenAIClient(baseURL, model string) error {
	key, err := GetAPIKey()
	if err != nil {
		return err
	}
	client := openai.NewClient(
		option.WithAPIKey(key),
		option.WithBaseURL(baseURL),
	)
	openaiClient = client
	SetModel(model)
	return nil
}

// SetModel updates the model used for subsequent LLM requests. It is safe to
// call from any goroutine (e.g. the TUI's /model command).
func SetModel(model string) {
	currentModel.Store(model)
}

var (
	bashTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "bash_tool",
				Description: openai.String("Run bash commands using this tool. Non-interactive: no TTY or stdin; use sudo -n for privileged commands."),
				Parameters: openai.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"command": map[string]any{
							"type":        "string",
							"description": "The bash command to run",
						},
						"reason": map[string]any{
							"type":        "string",
							"description": "The reason for running the bash command",
						},
					},
					"required": []string{"command", "reason"},
				},
			},
		},
	}

	spawnAgentsTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "spawn_agents",
				Description: openai.String("Spawn multiple sub-agents to work on sub-tasks in parallel"),
				Parameters: openai.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"sub_agents": map[string]any{
							"type": "array",
							"items": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"id": map[string]any{
										"type":        "integer",
										"description": "Unique identifier for this sub-agent",
									},
									"task": map[string]any{
										"type":        "string",
										"description": "The task for this sub-agent to complete",
									},
								},
								"required": []string{"id", "task"},
							},
						},
						"reason": map[string]any{
							"type":        "string",
							"description": "Why you are spawning sub-agents",
						},
					},
					"required": []string{"sub_agents", "reason"},
				},
			},
		},
	}

	webSearchTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "web_search",
				Description: openai.String("Search the web for information on a given topic"),
				Parameters: openai.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"topic": map[string]any{
							"type":        "string",
							"description": "The topic to search for",
						},
					},
					"required": []string{"topic"},
				},
			},
		},
	}

	urlFetchTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "url_fetch",
				Description: openai.String("Fetch the content of a given URL"),
				Parameters: openai.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"url": map[string]any{
							"type":        "string",
							"description": "The URL to fetch",
						},
					},
					"required": []string{"url"},
				},
			},
		},
	}

	mailTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "mail",
				Description: openai.String("Manage AgentMail inbox threads and messages: list threads, fetch a thread, send, reply, forward, or delete a thread."),
				Parameters: openai.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"action": map[string]any{
							"type":        "string",
							"description": "Action to perform: get_threads, get_thread, send_email, reply_to_message, forward_message, delete_thread",
							"enum":        []string{"get_threads", "get_thread", "send_email", "reply_to_message", "forward_message", "delete_thread"},
						},
						"thread_id": map[string]any{
							"type":        "string",
							"description": "Thread ID for get_thread or delete_thread",
						},
						"message_id": map[string]any{
							"type":        "string",
							"description": "Message ID for reply_to_message or forward_message",
						},
						"to": map[string]any{
							"type":        "string",
							"description": "Recipient email address",
						},
						"subject": map[string]any{
							"type":        "string",
							"description": "Subject for send_email",
						},
						"text": map[string]any{
							"type":        "string",
							"description": "Plain text body",
						},
						"html": map[string]any{
							"type":        "string",
							"description": "HTML body. You must always include this whenever sending an email. Without this, email clients won't be able to see the contents of the email.",
						},
						"reply_to": map[string]any{
							"type":        "string",
							"description": "Reply-to message id for reply_to_message",
						},
					},
					"required": []string{"action"},
				},
			},
		},
	}

	sendDocumentTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "send_document_over_telegram",
				Description: openai.String("Send a file as a document to the Telegram chat. Use this when the user needs a file delivered over Telegram."),
				Parameters: openai.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"filepath": map[string]any{
							"type":        "string",
							"description": "Complete file path of the file to send",
						},
					},
					"required": []string{"filepath"},
				},
			},
		},
	}

	sendImageTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "send_image_over_telegram",
				Description: openai.String("Send an image file to the Telegram chat. Use this when the user needs an image delivered over Telegram."),
				Parameters: openai.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"filepath": map[string]any{
							"type":        "string",
							"description": "Complete file path of the image to send",
						},
					},
					"required": []string{"filepath"},
				},
			},
		},
	}

	scheduleTaskTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "schedule_task",
				Description: openai.String("Schedule a task to run after a given interval. The task will be executed and the result sent to this chat."),
				Parameters: openai.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"task": map[string]any{
							"type":        "string",
							"description": "The task description that will be executed when the timer fires",
						},
						"interval": map[string]any{
							"type":        "string",
							"description": "Time interval (e.g. '10m', '1h', 'daily', 'hourly', 'weekly')",
						},
						"repeat": map[string]any{
							"type":        "boolean",
							"description": "Whether the task should repeat after each interval",
						},
						"reason": map[string]any{
							"type":        "string",
							"description": "Why you are scheduling this task",
						},
					},
					"required": []string{"task", "interval", "repeat"},
				},
			},
		},
	}

	cancelTaskTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "cancel_task",
				Description: openai.String("Cancel a previously scheduled task by its task ID."),
				Parameters: openai.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"task_id": map[string]any{
							"type":        "string",
							"description": "The ID of the task to cancel (e.g. 'task_1')",
						},
					},
					"required": []string{"task_id"},
				},
			},
		},
	}

	listTasksTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "list_scheduled_tasks",
				Description: openai.String("List all currently scheduled tasks for this chat."),
				Parameters: openai.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"reason": map[string]any{
							"type":        "string",
							"description": "Why you are listing tasks",
						},
					},
					"required": []string{},
				},
			},
		},
	}

	localScheduleTaskTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "local_schedule_task",
				Description: openai.String("Schedule a task to run after a given interval. The task will run in the background and the result will appear as a new user message. Use this for one-shot reminders or recurring checks."),
				Parameters: openai.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"task": map[string]any{
							"type":        "string",
							"description": "The task description that will be executed when the timer fires",
						},
						"interval": map[string]any{
							"type":        "string",
							"description": "Time interval (e.g. '10m', '1h', 'daily', 'hourly', 'weekly')",
						},
						"repeat": map[string]any{
							"type":        "boolean",
							"description": "Whether the task should repeat after each interval",
						},
						"reason": map[string]any{
							"type":        "string",
							"description": "Why you are scheduling this task",
						},
					},
					"required": []string{"task", "interval", "repeat"},
				},
			},
		},
	}

	localCancelTaskTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "local_cancel_task",
				Description: openai.String("Cancel a previously scheduled local task by its task ID."),
				Parameters: openai.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"task_id": map[string]any{
							"type":        "string",
							"description": "The ID of the task to cancel (e.g. 'task_1')",
						},
					},
					"required": []string{"task_id"},
				},
			},
		},
	}

	localListTasksTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "local_list_scheduled_tasks",
				Description: openai.String("List all currently scheduled local tasks."),
				Parameters: openai.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"reason": map[string]any{
							"type":        "string",
							"description": "Why you are listing tasks",
						},
					},
					"required": []string{},
				},
			},
		},
	}

	memoryAddTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "memory_add",
				Description: openai.String("Store a fact or preference about the user for long-term recall across conversations."),
				Parameters: openai.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"content": map[string]any{
							"type":        "string",
							"description": "The fact or preference to remember",
						},
					},
					"required": []string{"content"},
				},
			},
		},
	}

	memoryViewTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "memory_view",
				Description: openai.String("List all stored memories to recall what you know about the user."),
				Parameters: openai.FunctionParameters{
					"type":       "object",
					"properties": map[string]any{},
					"required":   []string{},
				},
			},
		},
	}

	memoryUpdateTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "memory_update",
				Description: openai.String("Update an existing memory with new content. Use when the user corrects a stored fact."),
				Parameters: openai.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"memory_id": map[string]any{
							"type":        "string",
							"description": "The ID of the memory to update",
						},
						"content": map[string]any{
							"type":        "string",
							"description": "The new content for the memory",
						},
					},
					"required": []string{"memory_id", "content"},
				},
			},
		},
	}

	memoryDeleteTool = openai.ChatCompletionToolUnionParam{
		OfFunction: &openai.ChatCompletionFunctionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        "memory_delete",
				Description: openai.String("Delete a stored memory by its ID. Use when a fact is no longer relevant."),
				Parameters: openai.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"memory_id": map[string]any{
							"type":        "string",
							"description": "The ID of the memory to delete",
						},
					},
					"required": []string{"memory_id"},
				},
			},
		},
	}

	orchestratorTools = []openai.ChatCompletionToolUnionParam{bashTool, spawnAgentsTool, webSearchTool, urlFetchTool, mailTool, localScheduleTaskTool, localCancelTaskTool, localListTasksTool, memoryAddTool, memoryViewTool, memoryUpdateTool, memoryDeleteTool}
	subAgentTools     = []openai.ChatCompletionToolUnionParam{bashTool, webSearchTool, urlFetchTool}
	TelegramTools     = []openai.ChatCompletionToolUnionParam{bashTool, spawnAgentsTool, sendDocumentTool, sendImageTool, webSearchTool, urlFetchTool, mailTool, scheduleTaskTool, cancelTaskTool, listTasksTool, memoryAddTool, memoryViewTool, memoryUpdateTool, memoryDeleteTool}
)

func OpenAIManager(ctx context.Context, localMessages *[]openai.ChatCompletionMessageParamUnion) string {
	return openAIManagerWithTools(ctx, localMessages, orchestratorTools)
}

func OpenAIManagerWithTools(ctx context.Context, localMessages *[]openai.ChatCompletionMessageParamUnion, tools []openai.ChatCompletionToolUnionParam) string {
	return openAIManagerWithTools(ctx, localMessages, tools)
}

func openAIManagerWithTools(ctx context.Context, localMessages *[]openai.ChatCompletionMessageParamUnion, tools []openai.ChatCompletionToolUnionParam) string {
	// maxToolIterations := 40
	convID := GetWebConvID(ctx)

	for {
		chatCompletion, err := openaiClient.Chat.Completions.New(
			ctx,
			openai.ChatCompletionNewParams{
				Messages:          *localMessages,
				Model:             currentModel.Load().(string),
				Tools:             tools,
				ParallelToolCalls: openai.Bool(true),
				ReasoningEffort:   "medium",
			},
		)
		if err != nil {
			if ctx.Err() != nil {
				// Cancellation is user-initiated; report it as a state change,
				// not as a model error.
				if convID != "" && WebHook != nil {
					WebHook.Broadcast(Envelope{Type: "status", Content: "Run cancelled.", ConversationID: convID})
				}
				return ""
			}
			if PrintHook != nil {
				PrintHook(fmt.Sprintf("[ERROR] %v\n", err))
			} else {
				DebugPrint("[ERROR] %v\n", err)
			}
			if convID != "" && WebHook != nil {
				WebHook.Broadcast(Envelope{Type: "error", Content: fmt.Sprintf("%v", err), ConversationID: convID})
			}
			return ""
		}

		msg := chatCompletion.Choices[0].Message.ToParam()
		*localMessages = append(*localMessages, msg)

		toolCalls := chatCompletion.Choices[0].Message.ToolCalls

		if len(toolCalls) == 0 {
			return chatCompletion.Choices[0].Message.Content
		}

		// Display intermediate content when there are tool calls
		if IntermediateHook != nil && chatCompletion.Choices[0].Message.Content != "" {
			IntermediateHook(chatCompletion.Choices[0].Message.Content)
		}
		if convID != "" && WebHook != nil && chatCompletion.Choices[0].Message.Content != "" {
			WebHook.Broadcast(Envelope{Type: "intermediate", Content: chatCompletion.Choices[0].Message.Content, ConversationID: convID})
		}

		DebugPrint("===Tool Calls===\n")
		for _, tool := range toolCalls {
			var toolArguments map[string]any

			err := json.Unmarshal([]byte(tool.Function.Arguments), &toolArguments)
			if err != nil {
				if PrintHook != nil {
					PrintHook(fmt.Sprintf("[ERROR] parsing arguments: %v\n", err))
				} else {
					DebugPrint("[ERROR] parsing arguments: %v\n", err)
				}
				continue
			}

			toolName := tool.Function.Name
			summary := summarizeToolCall(toolName, toolArguments)
			details := formatToolDetails(toolName, toolArguments)

			if StatusHook != nil {
				StatusHook(fmt.Sprintf("⚡ %s", summary))
			}
			if convID != "" && WebHook != nil {
				WebHook.Broadcast(Envelope{Type: "status", Content: fmt.Sprintf("⚡ %s", summary), ConversationID: convID})
			}
			if PrintHook != nil {
				PrintHook(fmt.Sprintf("TOOL:%s|||%s|||%s\n", toolName, summary, details))
			}
			if convID != "" && WebHook != nil {
				WebHook.Broadcast(Envelope{Type: "tool_call", ID: tool.ID, Tool: toolName, Summary: summary, Details: details, ConversationID: convID})
			}

			toolResult, err := ExecuteTool(toolName, toolArguments)
			if err != nil {
				toolResult = err.Error()
			}

			if convID != "" && WebHook != nil {
				WebHook.Broadcast(Envelope{Type: "tool_result", ID: tool.ID, Tool: toolName, Content: truncateForUI(toolResult, 6000), ConversationID: convID})
			}

			*localMessages = append(*localMessages, openai.ToolMessage(toolResult, tool.ID))
		}
	}

}

func summarizeToolCall(name string, args map[string]any) string {
	switch name {
	case "bash_tool":
		if cmd, ok := args["command"].(string); ok && cmd != "" {
			if len(cmd) > 60 {
				return "bash: " + cmd[:60] + "..."
			}
			return "bash: " + cmd
		}
	case "spawn_agents":
		if agents, ok := args["sub_agents"].([]any); ok {
			return fmt.Sprintf("spawn %d sub-agents", len(agents))
		}
		return "spawn agents"
	case "web_search":
		if topic, ok := args["topic"].(string); ok && topic != "" {
			if len(topic) > 60 {
				return "search: " + topic[:60] + "..."
			}
			return "search: " + topic
		}
	case "url_fetch":
		if u, ok := args["url"].(string); ok && u != "" {
			if len(u) > 60 {
				return "fetch: " + u[:60] + "..."
			}
			return "fetch: " + u
		}
	case "mail":
		if action, ok := args["action"].(string); ok && action != "" {
			return "mail: " + action
		}
	case "schedule_task", "local_schedule_task":
		if task, ok := args["task"].(string); ok && task != "" {
			if len(task) > 60 {
				return "schedule: " + task[:60] + "..."
			}
			return "schedule: " + task
		}
	case "memory_add":
		if content, ok := args["content"].(string); ok && content != "" {
			if len(content) > 60 {
				return "memory add: " + content[:60] + "..."
			}
			return "memory add: " + content
		}
	case "memory_view":
		return "list memories"
	case "memory_delete":
		if id, ok := args["memory_id"].(string); ok && id != "" {
			return "memory delete: " + id
		}
	case "memory_update":
		if id, ok := args["memory_id"].(string); ok && id != "" {
			return "memory update: " + id
		}
	case "send_document_over_telegram":
		if path, ok := args["filepath"].(string); ok && path != "" {
			return "send document: " + path
		}
	case "send_image_over_telegram":
		if path, ok := args["filepath"].(string); ok && path != "" {
			return "send image: " + path
		}
	case "cancel_task", "local_cancel_task":
		if id, ok := args["task_id"].(string); ok && id != "" {
			return "cancel task: " + id
		}
	case "list_scheduled_tasks", "local_list_scheduled_tasks":
		return "list tasks"
	}

	if reason, ok := args["reason"].(string); ok && reason != "" {
		if len(reason) > 60 {
			return reason[:60] + "..."
		}
		return reason
	}

	return name
}

func formatToolDetails(name string, args map[string]any) string {
	switch name {
	case "bash_tool":
		cmd, _ := args["command"].(string)
		reason, _ := args["reason"].(string)
		var b strings.Builder
		if cmd != "" {
			b.WriteString("Command: " + cmd)
		}
		if reason != "" {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString("Reason:  " + reason)
		}
		return b.String()

	case "spawn_agents":
		agents, ok := args["sub_agents"].([]any)
		if !ok || len(agents) == 0 {
			return ""
		}
		var b strings.Builder
		for i, raw := range agents {
			agent, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			task, _ := agent["task"].(string)
			if task != "" {
				b.WriteString(fmt.Sprintf("  Agent %d: %s\n", i+1, task))
			}
		}
		reason, _ := args["reason"].(string)
		if reason != "" {
			b.WriteString("Reason: " + reason)
		}
		return strings.TrimRight(b.String(), "\n")

	case "web_search":
		topic, _ := args["topic"].(string)
		return "Query: " + topic

	case "url_fetch":
		u, _ := args["url"].(string)
		return "URL: " + u

	case "mail":
		action, _ := args["action"].(string)
		var b strings.Builder
		b.WriteString("Action: " + action)
		if to, ok := args["to"].(string); ok && to != "" {
			b.WriteString("\nTo:      " + to)
		}
		if subject, ok := args["subject"].(string); ok && subject != "" {
			b.WriteString("\nSubject: " + subject)
		}
		if threadID, ok := args["thread_id"].(string); ok && threadID != "" {
			b.WriteString("\nThread:  " + threadID)
		}
		if messageID, ok := args["message_id"].(string); ok && messageID != "" {
			b.WriteString("\nMessage: " + messageID)
		}
		return b.String()

	case "schedule_task", "local_schedule_task":
		task, _ := args["task"].(string)
		interval, _ := args["interval"].(string)
		repeat, _ := args["repeat"].(bool)
		repeatStr := "one-shot"
		if repeat {
			repeatStr = "repeating"
		}
		return fmt.Sprintf("Task:     %s\nInterval: %s (%s)", task, interval, repeatStr)

	case "memory_add":
		content, _ := args["content"].(string)
		return "Content: " + content

	case "memory_view":
		return ""

	case "memory_delete":
		id, _ := args["memory_id"].(string)
		return "ID: " + id

	case "memory_update":
		id, _ := args["memory_id"].(string)
		content, _ := args["content"].(string)
		return fmt.Sprintf("ID:      %s\nContent: %s", id, content)

	case "send_document_over_telegram", "send_image_over_telegram":
		path, _ := args["filepath"].(string)
		return "File: " + path

	case "cancel_task", "local_cancel_task":
		id, _ := args["task_id"].(string)
		return "Task ID: " + id

	case "list_scheduled_tasks", "local_list_scheduled_tasks":
		return ""
	}

	return ""
}
