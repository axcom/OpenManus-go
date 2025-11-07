package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"openmanus/agent"
	"openmanus/llm"
	"openmanus/llm/history"
	"openmanus/tool"

	"github.com/axcom/ninego/log"
)

// Flow 定义任务流执行器接口
type Executor interface {
	Execute(ctx context.Context, prompt string) (string, error)
}

type PlanningFlow struct {
	BaseFlow
	llmClient *agent.LLMClient
}

// NewBaseFlow 创建基础任务流
func NewPlanningFlow(agents map[string]agent.IBaseAgent, tools *tool.ToolCollection, llmClient *agent.LLMClient) *PlanningFlow {
	return &PlanningFlow{BaseFlow: *NewBaseFlow(agents, tools),
		llmClient: llmClient,
	}
}

// Execute 执行任务流
func (f *PlanningFlow) Execute(ctx context.Context, prompt string) (string, error) {
	log.Infof("开始执行任务流，提示: %s", prompt)

	// 1. 分析任务，确定需要哪些智能体参与
	agents, err := f.analyzeTask(ctx, prompt)
	if err != nil {
		return "", fmt.Errorf("任务分析失败: %v", err)
	}

	// 2. 创建结果通道
	resultChan := make(chan agentResult, len(agents))
	errorChan := make(chan error, len(agents))

	// 3. 启动智能体协程
	var wg sync.WaitGroup
	for _, agentName := range agents {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			log.Infof("智能体 %s 开始执行", name)
			result, err := f.Agents[name].Run(ctx, prompt) //Act()
			if err != nil {
				errorChan <- fmt.Errorf("智能体 %s 执行失败: %v", name, err)
				return
			}
			resultChan <- agentResult{
				agentName: name,
				result:    result,
			}
		}(agentName)
	}

	// 4. 等待所有智能体完成
	go func() {
		wg.Wait()
		close(resultChan)
		close(errorChan)
	}()

	// 5. 收集结果和错误
	var results []agentResult
	var errors []error

	for result := range resultChan {
		results = append(results, result)
	}
	for err := range errorChan {
		errors = append(errors, err)
	}

	// 6. 如果有错误，返回第一个错误
	if len(errors) > 0 {
		return "", errors[0]
	}

	// 7. 整合结果
	finalResult, err := f.integrateResults(ctx, prompt, results)
	if err != nil {
		return "", fmt.Errorf("结果整合失败: %v", err)
	}

	return finalResult, nil
}

// agentResult 智能体执行结果
type agentResult struct {
	agentName string
	result    string
}

// analyzeTask 分析任务，确定需要哪些智能体参与
func (f *PlanningFlow) analyzeTask(ctx context.Context, prompt string) ([]string, error) {
	// 构造系统提示词
	systemPrompt := `你是一个任务分析专家，需要分析用户任务并选择合适的智能体来执行。
请仔细分析任务的特点和需求，选择最合适的智能体组合。

可用的智能体及其特点：
%s

请分析任务，并返回需要参与的智能体列表（JSON 格式）。
返回格式示例：
{
    "agents": ["manus", "react"],
    "reason": "任务需要多步骤推理和工具使用"
}`
	agentDesc := ""
	for name, agent := range f.Agents {
		agentDesc += name + "\n" + agent.GetDescription()
	}
	systemPrompt = fmt.Sprintf(systemPrompt, agentDesc)

	// 调用 LLM 分析任务
	llmResp, err := f.llmClient.Ask([]llm.Message{
		&history.HistoryMessage{
			Role:    "system",
			Content: []history.ContentBlock{history.ContentBlock{Type: "text", Text: systemPrompt}},
		},
		&history.HistoryMessage{
			Role:    "user",
			Content: []history.ContentBlock{history.ContentBlock{Type: "text", Text: prompt}},
		},
	}, "")
	if err != nil {
		return nil, fmt.Errorf("LLM 调用失败: %v", err)
	}

	// 解析 LLM 输出
	var response struct {
		Agents []string `json:"agents"`
		Reason string   `json:"reason"`
	}
	log.Debug("llmResponse->", llmResp.GetContent())
	responseText := strings.TrimSpace(llmResp.GetContent())
	responseText = strings.TrimPrefix(responseText, "```json")
	responseText = strings.TrimSuffix(responseText, "```")
	if err := json.Unmarshal([]byte(responseText), &response); err != nil {
		return nil, fmt.Errorf("解析智能体列表失败: %v", err)
	}

	// 验证智能体是否存在
	for _, agentName := range response.Agents {
		if _, ok := f.Agents[agentName]; !ok {
			return nil, fmt.Errorf("未知的智能体: %s", agentName)
		}
	}

	// 记录选择原因
	log.Infof("智能体选择原因: %s", response.Reason)

	return response.Agents, nil
}

// integrateResults 整合多个智能体的执行结果
func (f *PlanningFlow) integrateResults(ctx context.Context, prompt string, results []agentResult) (string, error) {
	// 构造系统提示词
	systemPrompt := `你是一个结果整合专家，需要整合多个智能体的执行结果，给出最终答案。
请仔细分析每个智能体的输出，提取有用信息，并给出一个完整的、连贯的回答。`

	// 构造结果提示词
	var resultsText strings.Builder
	for _, r := range results {
		resultsText.WriteString(fmt.Sprintf("%s 的结果：\n%s\n\n", r.agentName, r.result))
	}

	// 调用 LLM 整合结果
	llmResp, err := f.llmClient.Ask([]llm.Message{
		&history.HistoryMessage{
			Role:    "system",
			Content: []history.ContentBlock{history.ContentBlock{Type: "text", Text: systemPrompt}},
		},
		&history.HistoryMessage{
			Role:    "user",
			Content: []history.ContentBlock{history.ContentBlock{Type: "text", Text: fmt.Sprintf("原始任务：%s\n\n各智能体执行结果：\n%s", prompt, resultsText.String())}},
		},
	}, "")
	if err != nil {
		return "", fmt.Errorf("LLM 调用失败: %v", err)
	}

	return llmResp.GetContent(), nil
}
