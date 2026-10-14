/*
Copyright 2026 cjh2625.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"math"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
)

func dur(d time.Duration) *metav1.Duration { return &metav1.Duration{Duration: d} }

// 기대값은 따로 계산했다(Python, 식 37을 직접 계산).
func TestDalyInterval(t *testing.T) {
	cases := []struct {
		delta, m time.Duration
		want     float64 // 초
	}{
		{65 * time.Second, time.Hour, 641.4581},
		{207 * time.Second, time.Hour, 1086.7192},
		{40 * time.Second, 5 * time.Minute, 129.4002},
		{10 * time.Second, 10 * time.Minute, 102.9793},
		{700 * time.Second, 5 * time.Minute, 300}, // delta >= 2M이면 M
		{600 * time.Second, 5 * time.Minute, 300}, // 경계 delta == 2M
	}
	for _, c := range cases {
		got := dalyInterval(c.delta, c.m).Seconds()
		if math.Abs(got-c.want) > 0.001 {
			t.Errorf("dalyInterval(%v, %v) = %.4fs, want %.4fs", c.delta, c.m, got, c.want)
		}
	}
}

func TestEffectiveCheckpointIntervalPriority(t *testing.T) {
	measured := checkpointv1alpha1.CheckpointStatus{MeasuredCheckpointCost: dur(207 * time.Second)}
	cases := []struct {
		name         string
		spec         checkpointv1alpha1.CheckpointSpec
		status       checkpointv1alpha1.CheckpointStatus
		formula      string
		wantSeconds  float64
		wantCostSecs float64
	}{
		{"fixed wins over everything",
			checkpointv1alpha1.CheckpointSpec{BaseCheckpointInterval: dur(4 * time.Minute), AssumedMTBF: dur(time.Hour), CheckpointCostEstimate: dur(65 * time.Second)},
			measured, "fixed", 240, 0},
		{"user cost estimate wins over measured",
			checkpointv1alpha1.CheckpointSpec{AssumedMTBF: dur(time.Hour), CheckpointCostEstimate: dur(65 * time.Second)},
			measured, "daly", 641.4581, 65},
		{"measured cost when no estimate",
			checkpointv1alpha1.CheckpointSpec{AssumedMTBF: dur(time.Hour)},
			measured, "daly", 1086.7192, 207},
		{"MTBF but no cost known yet -> default",
			checkpointv1alpha1.CheckpointSpec{AssumedMTBF: dur(time.Hour)},
			checkpointv1alpha1.CheckpointStatus{}, "default", 600, 0}, // 10분
		{"no MTBF -> default even with a cost",
			checkpointv1alpha1.CheckpointSpec{CheckpointCostEstimate: dur(65 * time.Second)},
			measured, "default", 600, 0}, // 10분
	}
	for _, c := range cases {
		got := effectiveCheckpointInterval(c.spec, c.status)
		if got.Formula != c.formula || math.Abs(got.Interval.Seconds()-c.wantSeconds) > 0.001 || got.Cost.Seconds() != c.wantCostSecs {
			t.Errorf("%s: got %+v, want formula=%s interval=%.4fs cost=%.0fs", c.name, got, c.formula, c.wantSeconds, c.wantCostSecs)
		}
	}
}
