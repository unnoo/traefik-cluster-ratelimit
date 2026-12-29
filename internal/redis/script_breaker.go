package redis

import (
	"fmt"
	"sync"
	"time"
)

type ScriptWithBreaker struct {
	mu               sync.Mutex
	script           Script
	errorCount       int64
	nextAttempt      time.Time
	breakerThreshold int64
	reattemptPeriod  int64
}

func NewScriptWithBreaker(script Script, breakerThreshold int64, reattemptPeriod int64) Script {
	return &ScriptWithBreaker{
		script:           script,
		errorCount:       0,
		nextAttempt:      time.Now(),
		breakerThreshold: breakerThreshold,
		reattemptPeriod:  reattemptPeriod,
	}
}

func (swb *ScriptWithBreaker) Run(keys []string, args ...interface{}) (interface{}, error) {
	swb.mu.Lock()
	open := swb.errorCount >= swb.breakerThreshold && time.Now().Before(swb.nextAttempt)
	swb.mu.Unlock()
	if open {
		return nil, fmt.Errorf("breaker opened")
	}

	res, err := swb.script.Run(keys, args...)
	swb.mu.Lock()
	defer swb.mu.Unlock()
	if err == nil {
		swb.errorCount = 0
	} else {
		swb.errorCount++
		if swb.errorCount >= swb.breakerThreshold {
			swb.nextAttempt = time.Now().Add(time.Duration(swb.reattemptPeriod) * time.Second)
		}
	}
	return res, err
}
