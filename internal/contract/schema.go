package contract

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"unicode"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"
)

//go:embed workunit.schema.json
var workUnitSchemaBytes []byte

//go:embed artifact.schema.json
var artifactSchemaBytes []byte

func WorkUnitSchemaBytes() []byte {
	return workUnitSchemaBytes
}

func ArtifactSchemaBytes() []byte {
	return artifactSchemaBytes
}

// ExpectedWritePaths is a literal list of repository-relative write hints.
type ExpectedWritePaths []string

// ErrExpectedWrites identifies an invalid structured write declaration.
var ErrExpectedWrites = errors.New("invalid expected_writes")

func (wu *WorkUnit) UnmarshalYAML(decode func(any) error) error {
	type plainWorkUnit WorkUnit
	return DecodeExpectedWritesYAML(decode, (*plainWorkUnit)(wu))
}

// DecodeExpectedWritesYAML checks field presence before decoding a WorkUnit or
// split child because yaml.v3 skips field decoders for nulls.
func DecodeExpectedWritesYAML(decode func(any) error, target any) error {
	var fields map[string]yaml.Node
	if err := decode(&fields); err != nil {
		return err
	}
	if writes, present := fields["expected_writes"]; present && writes.ShortTag() == "!!null" {
		return fmt.Errorf("%w: must be a list of strings", ErrExpectedWrites)
	}
	return decode(target)
}

// UnmarshalYAML rejects implicit YAML scalar conversions and dropped null items.
func (paths *ExpectedWritePaths) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.SequenceNode {
		return fmt.Errorf("%w: must be a list of strings", ErrExpectedWrites)
	}
	decoded := make(ExpectedWritePaths, 0, len(node.Content))
	for _, item := range node.Content {
		if item.Kind != yaml.ScalarNode || item.ShortTag() != "!!str" {
			return fmt.Errorf("%w: item at line %d must be a string", ErrExpectedWrites, item.Line)
		}
		decoded = append(decoded, item.Value)
	}
	if err := ValidateExpectedWrites(decoded); err != nil {
		return fmt.Errorf("%w: %w", ErrExpectedWrites, err)
	}
	*paths = decoded
	return nil
}

func (paths *ExpectedWritePaths) UnmarshalJSON(data []byte) error {
	var decoded []string
	if err := json.Unmarshal(data, &decoded); err != nil {
		return fmt.Errorf("%w: %w", ErrExpectedWrites, err)
	}
	if decoded == nil {
		return fmt.Errorf("%w: must be a list of strings", ErrExpectedWrites)
	}
	if err := ValidateExpectedWrites(decoded); err != nil {
		return fmt.Errorf("%w: %w", ErrExpectedWrites, err)
	}
	*paths = decoded
	return nil
}

// ValidateExpectedWrites checks the declaration without inspecting the filesystem.
func ValidateExpectedWrites(paths []string) error {
	seen := make(map[string]bool, len(paths))
	for _, path := range paths {
		if !fs.ValidPath(path) || path == "." || strings.TrimSpace(path) != path ||
			strings.ContainsAny(path, "\\:*?[]{}<>`#~|&") || strings.ContainsFunc(path, unicode.IsControl) {
			return fmt.Errorf("invalid expected_writes path %q: use a clean repository-relative path", path)
		}
		for _, part := range strings.Split(path, "/") {
			if strings.TrimSpace(part) != part {
				return fmt.Errorf("invalid expected_writes path %q: padded component", path)
			}
		}
		if seen[path] {
			return fmt.Errorf("duplicate expected_writes path %q", path)
		}
		seen[path] = true
	}
	return nil
}

func ValidateWorkUnit(wu *WorkUnit) error {
	if wu == nil {
		return fmt.Errorf("work unit is nil")
	}
	if err := ValidateBaseBranch(wu.BaseBranch); err != nil {
		return err
	}
	if err := ValidateExpectedWrites(wu.ExpectedWrites); err != nil {
		return err
	}
	for i := range wu.Subtasks {
		if err := ValidateWorkUnit(&wu.Subtasks[i]); err != nil {
			return err
		}
	}
	compiler := jsonschema.NewCompiler()
	schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(workUnitSchemaBytes))
	if err != nil {
		return fmt.Errorf("failed to unmarshal workunit schema: %w", err)
	}
	if err := compiler.AddResource("workunit.schema.json", schemaDoc); err != nil {
		return fmt.Errorf("failed to add workunit schema resource: %w", err)
	}
	schema, err := compiler.Compile("workunit.schema.json")
	if err != nil {
		return fmt.Errorf("failed to compile workunit schema: %w", err)
	}

	rawJSON, err := json.Marshal(wu)
	if err != nil {
		return fmt.Errorf("failed to marshal workunit: %w", err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(rawJSON))
	if err != nil {
		return fmt.Errorf("failed to unmarshal workunit instance: %w", err)
	}

	if err := schema.Validate(inst); err != nil {
		return fmt.Errorf("work unit schema validation failed: %w", formatValidationError(wu, err))
	}
	return nil
}

func ValidateArtifact(art *Artifact) error {
	if art == nil {
		return fmt.Errorf("artifact is nil")
	}
	compiler := jsonschema.NewCompiler()
	schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(artifactSchemaBytes))
	if err != nil {
		return fmt.Errorf("failed to unmarshal artifact schema: %w", err)
	}
	if err := compiler.AddResource("artifact.schema.json", schemaDoc); err != nil {
		return fmt.Errorf("failed to add artifact schema resource: %w", err)
	}
	schema, err := compiler.Compile("artifact.schema.json")
	if err != nil {
		return fmt.Errorf("failed to compile artifact schema: %w", err)
	}

	rawJSON, err := json.Marshal(art)
	if err != nil {
		return fmt.Errorf("failed to marshal artifact: %w", err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(rawJSON))
	if err != nil {
		return fmt.Errorf("failed to unmarshal artifact instance: %w", err)
	}

	if err := schema.Validate(inst); err != nil {
		return fmt.Errorf("artifact schema validation failed: %w", err)
	}
	return nil
}

func formatValidationError(wu *WorkUnit, schemaErr error) error {
	var missing []string
	if strings.TrimSpace(wu.Objective) == "" {
		missing = append(missing, "objective")
	}
	if wu.Constraints == nil {
		missing = append(missing, "constraints")
	}
	if len(wu.Acceptance) == 0 {
		missing = append(missing, "acceptance")
	}
	if strings.TrimSpace(wu.Workflow) == "" {
		missing = append(missing, "workflow")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing or empty required fields [%s]: %w", strings.Join(missing, ", "), schemaErr)
	}
	return schemaErr
}

//go:embed config.schema.json
var configSchemaBytes []byte

// ValidateConfigJSON validates raw configuration JSON, including tracker types.
func ValidateConfigJSON(data []byte) error {
	compiler := jsonschema.NewCompiler()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(configSchemaBytes))
	if err != nil {
		return err
	}
	if err = compiler.AddResource("config.schema.json", doc); err != nil {
		return err
	}
	schema, err := compiler.Compile("config.schema.json")
	if err != nil {
		return err
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return err
	}
	if err = schema.Validate(instance); err != nil {
		return fmt.Errorf("tracker configuration in .swarm/config.yaml: %w", err)
	}
	return nil
}

//go:embed archive.schema.json
var archiveSchemaBytes []byte

func validateArchiveSchema(manifest *ArchiveManifest) error {
	compiler := jsonschema.NewCompiler()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(archiveSchemaBytes))
	if err != nil {
		return err
	}
	if err = compiler.AddResource("archive.schema.json", doc); err != nil {
		return err
	}
	schema, err := compiler.Compile("archive.schema.json")
	if err != nil {
		return err
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return err
	}
	return schema.Validate(instance)
}
