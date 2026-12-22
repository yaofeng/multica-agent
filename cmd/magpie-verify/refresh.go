package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
)

func jsonNumberAsFloat(value any) (float64, bool) {
	switch typed := value.(type) {
	case json.Number:
		parsed, err := strconv.ParseFloat(string(typed), 64)
		return parsed, err == nil
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case float64:
		return typed, true
	default:
		return 0, false
	}
}

func runRefreshModels(sourcePath, destPath string) error {
	raw, err := os.ReadFile(sourcePath)
	if err != nil {
		return err
	}
	sourceValue, err := decodeOrderedJSON(raw)
	if err != nil {
		return err
	}
	source, ok := sourceValue.(*orderedMap)
	if !ok {
		return fmt.Errorf("catalog is not a JSON object")
	}
	modelsValue, ok := source.get("models")
	models, ok2 := modelsValue.([]any)
	if !ok || !ok2 || len(models) == 0 {
		return fmt.Errorf("catalog has no models array")
	}
	templateValue, ok := models[0].(*orderedMap)
	if !ok {
		return fmt.Errorf("catalog's first model is not an object")
	}

	var maxPriority float64
	hasPriority := false
	for _, rawModel := range models {
		model, ok := rawModel.(*orderedMap)
		if !ok {
			continue
		}
		priorityValue, exists := model.get("priority")
		if !exists {
			if !hasPriority || 0 > maxPriority {
				maxPriority = 0
				hasPriority = true
			}
			continue
		}
		if priority, ok := jsonNumberAsFloat(priorityValue); ok {
			if !hasPriority || priority > maxPriority {
				maxPriority = priority
				hasPriority = true
			}
		}
	}
	if !hasPriority {
		maxPriority = 0
	}

	template := trimFixtureText(templateValue).(*orderedMap)
	user := template.clone()
	user.set("slug", "user/custom-model")
	user.set("display_name", "User Custom")
	priority := maxPriority + 1
	if math.Trunc(priority) == priority {
		user.set("priority", int64(priority))
	} else {
		user.set("priority", priority)
	}

	output := newOrderedMap()
	output.set("models", []any{template, user})
	if err := os.WriteFile(destPath, []byte(encodeJSONCompact(output)), 0o644); err != nil {
		return err
	}
	fmt.Printf("refreshed %s\n", destPath)
	return nil
}
