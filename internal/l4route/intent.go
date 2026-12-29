package l4route

import (
	"context"
	"os"
	"sync"

	"teda/internal/localrecall"
)

// Compare the requested outcome with examples from both sides of the
// routing boundary. A clear winner supplies semantic evidence, while the decision model
// separately scores confusion against the current project's candidate list.
var independentObjectives = []string{
	"创建一种具体的新产品，设计和实现具有明确用途的独立工程",
	"设计并从头开发一款具有独立题材的新游戏，可在多种平台运行",
	"请帮我做一个客服管理平台",
	"开发一款供市民预约办事的系统",
	"帮我实现一个新应用或面向具体业务的工具",
	"想开发新的独立产品，有明确用途或题材",
}

var otherObjectives = []string{
	"修改和优化已有项目的功能，修复已经存在的问题",
	"继续、暂停或恢复目前的任务",
	"搬动或复制已有文件",
	"查阅历史记录，询问已有项目",
	"只说要新建项目，但没有说明用途",
	"给以前已经做好的游戏优化体验，使游戏更好玩",
	"继续已有项目，增加一种玩法或给它新增一个功能",
	"请更新已有产品界面，添加功能",
}

func hasIndependentObjective(ctx context.Context, objective string) (bool, error) {
	weight := localrecall.DefaultHostModelPath()
	if err := localrecall.CheckServerBinary(localrecall.DefaultServerBinary()); err != nil {
		return false, err
	}
	if _, _, err := localrecall.VerifyWeightFile(ctx, weight, localrecall.DefaultModelSpec(), true); err != nil {
		return false, err
	}
	dir, err := os.MkdirTemp("", "teda-route-*")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(dir)
	runtime := localrecall.NewLlamaRuntime(localrecall.RuntimeConfig{RuntimeDir: dir})
	if err := runtime.Start(ctx, weight); err != nil {
		return false, err
	}
	defer runtime.Stop(context.Background())

	query, err := runtime.Embed(ctx, objective)
	if err != nil {
		return false, err
	}
	independent, other, err := objectiveExamples(ctx, runtime)
	if err != nil {
		return false, err
	}
	bestMatch := func(examples [][]float32) float64 {
		best := -1.0
		for _, reference := range examples {
			best = max(best, localrecall.DotProduct(query, reference))
		}
		return best
	}
	return bestMatch(independent) > bestMatch(other), nil
}

// This process-wide cache contains only built-in examples. Each request
// verifies the same pinned model before comparing its query to these vectors.
var objectiveVectors struct {
	sync.Mutex
	independent, other [][]float32
}

func objectiveExamples(ctx context.Context, runtime *localrecall.LlamaRuntime) ([][]float32, [][]float32, error) {
	objectiveVectors.Lock()
	defer objectiveVectors.Unlock()
	if objectiveVectors.independent != nil {
		return objectiveVectors.independent, objectiveVectors.other, nil
	}
	embed := func(examples []string) ([][]float32, error) {
		vectors := make([][]float32, 0, len(examples))
		for _, example := range examples {
			reference, err := runtime.Embed(ctx, example)
			if err != nil {
				return nil, err
			}
			vectors = append(vectors, reference)
		}
		return vectors, nil
	}
	independent, err := embed(independentObjectives)
	if err != nil {
		return nil, nil, err
	}
	other, err := embed(otherObjectives)
	if err != nil {
		return nil, nil, err
	}
	objectiveVectors.independent, objectiveVectors.other = independent, other
	return independent, other, nil
}
