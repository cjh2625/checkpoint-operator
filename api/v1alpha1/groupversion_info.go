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

// Package v1alpha1은 checkpoint v1alpha1 API 그룹의 스키마 정의를 담는다.
// +kubebuilder:object:generate=true
// +groupName=checkpoint.example.com
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// 이 객체들을 등록할 때 쓰는 그룹 버전. controller-gen 같은 applyconfiguration 생성기가 이 이름을 쓴다.
	SchemeGroupVersion = schema.GroupVersion{Group: "checkpoint.example.com", Version: "v1alpha1"}

	// SchemeGroupVersion의 별칭(하위 호환용).
	GroupVersion = SchemeGroupVersion

	// Go 타입을 GroupVersionKind 스킴에 추가하는 빌더.
	SchemeBuilder = runtime.NewSchemeBuilder(func(scheme *runtime.Scheme) error {
		metav1.AddToGroupVersion(scheme, SchemeGroupVersion)
		return nil
	})

	// 이 그룹 버전의 타입을 주어진 스킴에 추가한다.
	AddToScheme = SchemeBuilder.AddToScheme
)
