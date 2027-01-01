package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	"dario.cat/mergo"
	"github.com/crossplane-contrib/function-go-templating/input/v1beta1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/fieldpath"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/crossplane/function-sdk-go/errors"
	"github.com/crossplane/function-sdk-go/logging"
	fnv1 "github.com/crossplane/function-sdk-go/proto/v1"
	"github.com/crossplane/function-sdk-go/request"
	"github.com/crossplane/function-sdk-go/resource"
	"github.com/crossplane/function-sdk-go/response"
)

// osFS is a dead-simple implementation of [io/fs.FS] that just wraps around
// [os.Open].
type osFS struct{}

func (*osFS) Open(name string) (fs.File, error) {
	return os.Open(filepath.Clean(name))
}

// Function uses Go templates to compose resources.
type Function struct {
	fnv1.UnimplementedFunctionRunnerServiceServer

	log            logging.Logger
	fsys           fs.FS
	ttl            time.Duration
	defaultSource  string
	defaultOptions string

	// disableExtraResources makes the function reject ExtraResources and keep
	// the extra and required resources of the request away from templates.
	disableExtraResources bool
	// disableCredentials keeps the credentials of the request away from
	// templates.
	disableCredentials bool
}

type YamlErrorContext struct {
	RelLine int
	AbsLine int
	Message string
	Context string
}

const (
	annotationKeyCompositionResourceName = "gotemplating.fn.crossplane.io/composition-resource-name"
	annotationKeyReady                   = "gotemplating.fn.crossplane.io/ready"
	annotationKeyTTL                     = "gotemplating.fn.crossplane.io/ttl"

	// readyStatusUnknown is the Kubernetes condition status value
	// (corev1.ConditionUnknown) that corresponds to resource.ReadyUnspecified.
	readyStatusUnknown = "Unknown"

	metaAPIVersion = "meta.gotemplating.fn.crossplane.io/v1alpha1"
)

// RunFunction runs the Function.
func (f *Function) RunFunction(_ context.Context, req *fnv1.RunFunctionRequest) (*fnv1.RunFunctionResponse, error) { //nolint:gocognit // this function needs to be refactored
	f.log.Debug("Running Function", "tag", req.GetMeta().GetTag())
	in := &v1beta1.GoTemplate{}

	rsp := response.To(req, f.ttl)

	if err := request.GetInput(req, in); err != nil {
		response.Fatal(rsp, errors.Wrapf(err, "cannot get Function input from %T", req))
		return rsp, nil
	}
	if in.Source == "" && f.defaultSource != "" {
		in.Source = v1beta1.FileSystemSource
		in.FileSystem = &v1beta1.TemplateSourceFileSystem{
			DirPath: f.defaultSource,
		}
	}

	if in.TTL != "" {
		ttlDuration, err := time.ParseDuration(in.TTL)
		if err == nil {
			rsp.Meta.Ttl = durationpb.New(ttlDuration)
		}
	}

	tg, err := NewTemplateSourceGetter(f.fsys, req.GetContext(), in)
	if err != nil {
		response.Fatal(rsp, errors.Wrap(err, "invalid function input"))
		return rsp, nil
	}

	f.log.Debug("template", "template", tg.GetTemplates())

	tmpl, err := GetNewTemplateWithFunctionMaps(in.Delims).Parse(tg.GetTemplates())
	if err != nil {
		response.Fatal(rsp, errors.Wrap(err, "invalid function input: cannot parse the provided templates"))
		return rsp, nil
	}

	if in.Options != nil || f.defaultOptions != "" {
		var o []string
		if in.Options != nil {
			o = *in.Options
		} else {
			o = strings.Split(f.defaultOptions, ",")
		}
		f.log.Debug("setting template options", "options", o)
		err = safeApplyTemplateOptions(tmpl, o)
		if err != nil {
			response.Fatal(rsp, errors.Wrap(err, "cannot apply template options"))
			return rsp, nil
		}
	}

	reqMap, err := convertToMap(req)
	if err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot convert request to map"))
		return rsp, nil
	}

	// Templates only see what the function is allowed to expose.
	if f.disableExtraResources {
		delete(reqMap, "extraResources")
		delete(reqMap, "requiredResources")
	}
	if f.disableCredentials {
		delete(reqMap, "credentials")
	}

	f.log.Debug("constructed request map", "request", reqMap)

	buf := &bytes.Buffer{}

	if err := tmpl.Execute(buf, reqMap); err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot execute template"))
		return rsp, nil
	}

	f.log.Debug("rendered manifests", "manifests", buf.String())

	// Parse the rendered manifests.
	var objs []*unstructured.Unstructured
	data := buf.String()
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewBufferString(data), 1024)

	lines := strings.Split(data, "\n")
	startLine := moveToNextDoc(lines, 1)
	docIndex := 0

	for {
		u := &unstructured.Unstructured{}
		if err := decoder.Decode(&u); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}

			var newErr error
			yamlErr := getYamlErrorContextFromErr(err, startLine, lines)
			if yamlErr == (YamlErrorContext{}) {
				newErr = err
			} else {
				ctx := strings.TrimSpace(yamlErr.Context)
				if len(ctx) > 80 {
					ctx = ctx[:80] + "..."
				}

				newErr = fmt.Errorf("error converting YAML to JSON: yaml: line %d (document %d, line %d) near: '%s': %s", yamlErr.AbsLine, docIndex+1, yamlErr.RelLine, ctx, yamlErr.Message)
			}

			response.Fatal(rsp, errors.Wrap(newErr, "cannot decode manifest"))
			return rsp, nil
		}

		if u == nil {
			continue
		}

		// When decoding YAML into an Unstructured object, unquoted values like booleans or integers
		// can inadvertently be set as annotations, leading to unexpected behavior in later processing
		// steps that assume string-only values, such as GetAnnotations.
		if _, _, err := unstructured.NestedStringMap(u.Object, "metadata", "annotations"); err != nil {
			m, _, _ := unstructured.NestedMap(u.Object, "metadata", "annotations")
			response.Fatal(rsp, errors.Wrapf(err, "invalid annotations in resource '%s resource-name=%v'", u.GroupVersionKind(), m[annotationKeyCompositionResourceName]))
			return rsp, nil
		}

		objs = append(objs, u)

		startLine = moveToNextDoc(lines, startLine)
		docIndex++
	}

	// Get the desired composite resource from the request.
	desiredComposite, err := request.GetDesiredCompositeResource(req)
	if err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot get desired composite resource"))
		return rsp, nil
	}

	// Get the observed composite resource from the request.
	observedComposite, err := request.GetObservedCompositeResource(req)
	if err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot get observed composite resource"))
		return rsp, nil
	}

	//  Get the desired composed resources from the request.
	desiredComposed, err := request.GetDesiredComposedResources(req)
	if err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot get desired composed resources"))
		return rsp, nil
	}

	// Initialize the requirements.
	requirements := &fnv1.Requirements{ExtraResources: make(map[string]*fnv1.ResourceSelector), Resources: make(map[string]*fnv1.ResourceSelector)} //nolint:staticcheck // continue supporting deprecated interface

	// Override the TTL if specified in the observed composite.
	if v, found := observedComposite.Resource.GetAnnotations()[annotationKeyTTL]; found {
		t, err := time.ParseDuration(v)
		if err != nil {
			f.log.Debug("Ignoring Ttl annotation, wrong format", v)
		}
		rsp.Meta.Ttl = durationpb.New(t)
		// Remove meta annotation.
		meta.RemoveAnnotations(observedComposite.Resource, annotationKeyTTL)
	}

	// Convert the rendered manifests to a list of desired composed resources.
	for _, obj := range objs {
		cd := resource.NewDesiredComposed()
		cd.Resource.Unstructured = *obj.DeepCopy()

		// TODO(ezgidemirel): Refactor to reduce cyclomatic complexity.
		// Check for ready state.
		var ready *resource.Ready
		if cd.Resource.GetAPIVersion() != metaAPIVersion {
			if v, found := cd.Resource.GetAnnotations()[annotationKeyReady]; found {
				// Kubernetes condition status uses "Unknown" where this
				// function uses "Unspecified". Accept "Unknown" as an alias
				// so users can pass a resource's condition status straight
				// through, e.g. via getResourceCondition.
				if v == readyStatusUnknown {
					v = string(resource.ReadyUnspecified)
				}

				if v != string(resource.ReadyTrue) && v != string(resource.ReadyUnspecified) && v != string(resource.ReadyFalse) {
					response.Fatal(rsp, errors.Errorf("invalid function input: invalid %q annotation value %q: must be True, False, or Unspecified", annotationKeyReady, v))
					return rsp, nil
				}

				r := resource.Ready(v)
				ready = &r

				// Remove meta annotation.
				meta.RemoveAnnotations(cd.Resource, annotationKeyReady)
			}
		}

		// TODO(ezgidemirel): Refactor to reduce cyclomatic complexity.
		// Handle if the composite resource appears in the rendered template.
		// Unless resource name annotation is present, update only the status and ready state of the desired composite resource.
		name, nameFound := obj.GetAnnotations()[annotationKeyCompositionResourceName]
		if cd.Resource.GetAPIVersion() == observedComposite.Resource.GetAPIVersion() && cd.Resource.GetKind() == observedComposite.Resource.GetKind() && !nameFound {
			dst := make(map[string]any)
			dstExists := true
			if err := desiredComposite.Resource.GetValueInto("status", &dst); err != nil {
				if fieldpath.IsNotFound(err) {
					dstExists = false
				} else {
					response.Fatal(rsp, errors.Wrap(err, "cannot get desired composite status"))
					return rsp, nil
				}
			}

			src := make(map[string]any)
			srcExists := true
			if err := cd.Resource.GetValueInto("status", &src); err != nil {
				if fieldpath.IsNotFound(err) {
					srcExists = false
				} else {
					response.Fatal(rsp, errors.Wrap(err, "cannot get templated composite status"))
					return rsp, nil
				}
			}

			// Only update status if there's either existing status or new status content.
			if dstExists || srcExists {
				if err := mergo.Merge(&dst, src, mergo.WithOverride); err != nil {
					response.Fatal(rsp, errors.Wrap(err, "cannot merge desired composite status"))
					return rsp, nil
				}

				if err := fieldpath.Pave(desiredComposite.Resource.Object).SetValue("status", dst); err != nil {
					response.Fatal(rsp, errors.Wrap(err, "cannot set desired composite status"))
					return rsp, nil
				}
			}

			// Set ready state.
			if ready != nil {
				desiredComposite.Ready = *ready
			}

			continue
		}

		// TODO(ezgidemirel): Refactor to reduce cyclomatic complexity.
		if cd.Resource.GetAPIVersion() == metaAPIVersion {
			switch obj.GetKind() {
			case "CompositeConnectionDetails":
				// Set composite resource's connection details.
				con, err := cd.Resource.GetStringObject("data")
				if err != nil {
					response.Fatal(rsp, errors.Wrap(err, "cannot get connection details data from CompositeConnectionDetails"))
					return rsp, nil
				}
				for k, v := range con {
					d, err := base64.StdEncoding.DecodeString(v)
					if err != nil {
						response.Fatal(rsp, errors.Wrapf(err, "cannot decode base64 connection detail for key %q", k))
						return rsp, nil
					}
					desiredComposite.ConnectionDetails[k] = d
				}
			case "ClaimConditions":
				var conditions []TargetedCondition
				if err = cd.Resource.GetValueInto("conditions", &conditions); err != nil {
					response.Fatal(rsp, errors.Wrap(err, "cannot get Conditions from input"))
					return rsp, nil
				}
				err := UpdateClaimConditions(rsp, conditions...)
				if err != nil {
					return rsp, nil //nolint:nilerr // Fatal response was generated by the called function.
				}
				f.log.Debug("updating ClaimConditions", "conditions", rsp.GetConditions())
			case "Context":
				contextData := make(map[string]any)
				if err = cd.Resource.GetValueInto("data", &contextData); err != nil {
					response.Fatal(rsp, errors.Wrap(err, "cannot get Contexts from input"))
					return rsp, nil
				}
				mergedCtx, err := f.MergeContext(req, contextData)
				if err != nil {
					response.Fatal(rsp, errors.Wrapf(err, "cannot merge Context"))
					return rsp, nil
				}

				for key, v := range mergedCtx {
					vv, err := structpb.NewValue(v)
					if err != nil {
						response.Fatal(rsp, errors.Wrap(err, "cannot convert value to structpb.Value"))
						return rsp, nil
					}
					f.log.Debug("Updating Composition environment", "key", key, "data", v)
					response.SetContextKey(rsp, key, vv)
				}
			case "ExtraResources":
				if f.disableExtraResources {
					response.Fatal(rsp, errors.New("ExtraResources are disabled by the function configuration"))
					return rsp, nil
				}

				// Set extra resources requirements.
				ers := make(ExtraResourcesRequirements)
				if err = cd.Resource.GetValueInto("requirements", &ers); err != nil {
					response.Fatal(rsp, errors.Wrap(err, "cannot get extra resources requirements"))
					return rsp, nil
				}
				for k, v := range ers {
					if _, found := requirements.GetExtraResources()[k]; found { //nolint:staticcheck // need to support Crossplane v1
						response.Fatal(rsp, errors.Errorf("duplicate extra resource key %q", k))
						return rsp, nil
					}
					requirements.Resources[k] = v.ToResourceSelector()
					if v.Namespace == "" {
						requirements.ExtraResources[k] = v.ToResourceSelector() //nolint:staticcheck // need to support Crossplane v1
					}
				}
			default:
				response.Fatal(rsp, errors.Errorf("invalid kind %q for apiVersion %q - must be one of CompositeConnectionDetails, Context or ExtraResources", obj.GetKind(), metaAPIVersion))
				return rsp, nil
			}

			continue
		}

		// Set ready state.
		if ready != nil {
			cd.Ready = *ready
		}

		// Remove resource name annotation.
		meta.RemoveAnnotations(cd.Resource, annotationKeyCompositionResourceName)

		// Add resource to the desired composed resources map.
		if !nameFound {
			response.Fatal(rsp, errors.Errorf("%q template is missing required %q annotation", obj.GetKind(), annotationKeyCompositionResourceName))
			return rsp, nil
		}

		desiredComposed[resource.Name(name)] = cd
	}

	f.log.Debug("desired composite resource", "desiredComposite:", desiredComposite)
	f.log.Debug("constructed desired composed resources", "desiredComposed:", desiredComposed)

	if err := response.SetDesiredComposedResources(rsp, desiredComposed); err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot desired composed resources"))
		return rsp, nil
	}

	if err := response.SetDesiredCompositeResource(rsp, desiredComposite); err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot set desired composite resource"))
		return rsp, nil
	}

	if len(requirements.GetExtraResources()) > 0 || len(requirements.GetResources()) > 0 { //nolint:staticcheck // need to support Crossplane v1
		rsp.Requirements = requirements
	}

	if !f.disableExtraResources && len(req.GetExtraResources()) > 0 { //nolint:staticcheck // need to support Crossplane v1
		err = mergeExtraResourcesToContext(req, rsp)
		if err != nil {
			response.Fatal(rsp, errors.Wrap(err, "cannot get merge extra resources to content"))
			return rsp, nil
		}
	}

	if !f.disableExtraResources && len(req.GetRequiredResources()) > 0 {
		err = mergeRequiredResourcesToContext(req, rsp)
		if err != nil {
			response.Fatal(rsp, errors.Wrap(err, "cannot get merge required resources to content"))
			return rsp, nil
		}
	}

	f.log.Debug("Successfully composed desired resources", "source", in.Source, "count", len(objs))

	return rsp, nil
}

func convertToMap(req *fnv1.RunFunctionRequest) (map[string]any, error) {
	jReq, err := protojson.Marshal(req)
	if err != nil {
		return nil, errors.Wrap(err, "cannot marshal request from proto to json")
	}

	var mReq map[string]any
	if err := json.Unmarshal(jReq, &mReq); err != nil {
		return nil, errors.Wrap(err, "cannot unmarshal json to map[string]any")
	}

	_, ok := mReq["extraResources"]
	if !ok {
		r, ok := mReq["requiredResources"]
		if ok {
			mReq["extraResources"] = r
		}
	}

	return mReq, nil
}

func safeApplyTemplateOptions(templ *template.Template, options []string) (err error) {
	defer func() {
		rec := recover()
		if rec != nil {
			err = errors.Errorf("panic occurred while applying template options: %v", rec)
		}
	}()
	templ.Option(options...)
	return nil
}

func moveToNextDoc(lines []string, startLine int) int {
	for i := startLine; i <= len(lines); i++ {
		if strings.TrimSpace(lines[i-1]) == "---" && i > startLine {
			return i
		}
	}
	return startLine
}

func getYamlErrorContextFromErr(err error, startLine int, lines []string) YamlErrorContext {
	var relLine int
	n, scanErr := fmt.Sscanf(err.Error(), "error converting YAML to JSON: yaml: line %d:", &relLine)
	var errMsg string
	if scanErr == nil && n == 1 {
		// Extract the rest of the error message after the matched prefix.
		prefix := fmt.Sprintf("error converting YAML to JSON: yaml: line %d:", relLine)
		errStr := err.Error()
		if after, found := strings.CutPrefix(errStr, prefix); found {
			errMsg = strings.TrimSpace(after)
		}
	}
	if scanErr == nil && n == 1 {
		absLine := startLine + relLine
		if absLine-1 < len(lines) && absLine-1 >= 0 {
			return YamlErrorContext{
				RelLine: relLine,
				AbsLine: absLine,
				Message: errMsg,
				Context: lines[absLine-1],
			}
		}
	}
	return YamlErrorContext{}
}
