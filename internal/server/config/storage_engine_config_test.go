//
//  Copyright 2026 The InfiniFlow Authors. All Rights Reserved.
//
//  Licensed under the Apache License, Version 2.0 (the "License");
//  you may not use this file except in compliance with the License.
//  You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
//  Unless required by applicable law or agreed to in writing, software
//  distributed under the License is distributed on an "AS IS" BASIS,
//  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//  See the License for the specific language governing permissions and
//  limitations under the License.
//

package config

import (
	"strings"
	"testing"

	"github.com/spf13/viper"
)

func TestParseS3ConfigAddressingStyle(t *testing.T) {
	for _, test := range []struct {
		name   string
		values map[string]interface{}
		omitS3 bool
		want   string
	}{
		{name: "omitted key", values: map[string]interface{}{"region_name": "us-east-1"}, want: "path"},
		{name: "no s3 block", omitS3: true, want: "path"},
		{name: "explicit empty", values: map[string]interface{}{"addressing_style": ""}, want: ""},
		{name: "auto", values: map[string]interface{}{"addressing_style": "auto"}, want: "auto"},
		{name: "path", values: map[string]interface{}{"addressing_style": "path"}, want: "path"},
		{name: "virtual", values: map[string]interface{}{"addressing_style": "virtual"}, want: "virtual"},
	} {
		t.Run(test.name, func(t *testing.T) {
			v := viper.New()
			if !test.omitS3 {
				v.Set("s3", test.values)
			}
			cfg := &Config{}
			cfg.parseS3Config(v)
			if got := cfg.GetS3Config().AddressingStyle; got != test.want {
				t.Fatalf("AddressingStyle = %q, want %q", got, test.want)
			}
		})
	}
}

func TestParseS3ConfigAddressingStyleYAML(t *testing.T) {
	// Decode real YAML through Viper's YAML codec, not v.Set.
	// Bare `addressing_style:` is YAML null; viper v1.18.2 IsSet treats nil as
	// unset (viper.go#L1507, internal/encoding/yaml/codec.go#L12), so the
	// parser keeps the `path` default. Only a quoted empty string is explicit
	// empty and reaches the SDK default.
	for _, test := range []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "omitted key",
			yaml: "s3:\n  region_name: us-east-1\n",
			want: "path",
		},
		{
			name: "omitted s3 block",
			yaml: "{}\n",
			want: "path",
		},
		{
			name: "bare key YAML null",
			yaml: "s3:\n  addressing_style:\n",
			want: "path",
		},
		{
			name: "quoted empty",
			yaml: "s3:\n  addressing_style: \"\"\n",
			want: "",
		},
		{
			name: "auto",
			yaml: "s3:\n  addressing_style: auto\n",
			want: "auto",
		},
		{
			name: "path",
			yaml: "s3:\n  addressing_style: path\n",
			want: "path",
		},
		{
			name: "virtual",
			yaml: "s3:\n  addressing_style: virtual\n",
			want: "virtual",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			v := viper.New()
			v.SetConfigType("yaml")
			if err := v.ReadConfig(strings.NewReader(test.yaml)); err != nil {
				t.Fatalf("ReadConfig YAML: %v", err)
			}
			cfg := &Config{}
			cfg.parseS3Config(v)
			if got := cfg.GetS3Config().AddressingStyle; got != test.want {
				t.Fatalf("AddressingStyle = %q, want %q (IsSet(s3.addressing_style)=%v)", got, test.want, v.IsSet("s3.addressing_style"))
			}
		})
	}
}

func TestParseS3ConfigRegionAliases(t *testing.T) {
	for _, test := range []struct {
		name   string
		values map[string]interface{}
		want   string
	}{
		{name: "region name", values: map[string]interface{}{"region_name": "eu-west-1"}, want: "eu-west-1"},
		{name: "region fallback", values: map[string]interface{}{"region": "ap-southeast-2"}, want: "ap-southeast-2"},
		{name: "region name precedence", values: map[string]interface{}{"region_name": "eu-central-1", "region": "us-east-1"}, want: "eu-central-1"},
		{name: "empty region name", values: map[string]interface{}{"region_name": "", "region": "us-west-2"}, want: "us-west-2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			v := viper.New()
			v.Set("s3", test.values)
			cfg := &Config{}
			cfg.parseS3Config(v)
			if got := cfg.GetS3Config().Region; got != test.want {
				t.Fatalf("S3 region = %q, want %q", got, test.want)
			}
		})
	}
}
