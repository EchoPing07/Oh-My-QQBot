package llm

// CostCalculator 按模型价格算出花费。
// 价格单位是元 / M token。
func CostCalculator(promptTokens, completionTokens, cachedTokens int, priceIn, priceOut, cachePriceIn float64) float64 {
	// 缓存命中的部分按缓存价，剩余输入按正常价。
	uncachedPrompt := promptTokens - cachedTokens
	if uncachedPrompt < 0 {
		uncachedPrompt = 0
	}
	cachePrice := cachePriceIn
	if cachePrice <= 0 {
		cachePrice = priceIn
	}

	const perMillion = 1_000_000.0
	inCost := float64(uncachedPrompt) / perMillion * priceIn
	cacheCost := float64(cachedTokens) / perMillion * cachePrice
	outCost := float64(completionTokens) / perMillion * priceOut

	return inCost + cacheCost + outCost
}
