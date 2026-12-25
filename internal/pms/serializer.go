package pms

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/mariotoffia/ssm/internal/common"
	"github.com/mariotoffia/ssm/parser"
	"github.com/mariotoffia/ssm/support"
	"github.com/pkg/errors"
	"github.com/rs/zerolog/log"
)

// maxNamesInOneRead is the most parameters AWS reads in one GetParameters call.
const maxNamesInOneRead = 10

// Serializer handles the parameter store communication
type Serializer struct {
	// AWS Config to use when communicating
	config aws.Config
	// The name of the service using this library
	service string
	// Default tier if not specified.
	tier types.ParameterTier
}

// SeDefaultTier allows for change the tier. By default the
// serializer uses the standard tier.
func (p *Serializer) SeDefaultTier(tier types.ParameterTier) *Serializer {
	p.tier = tier
	return p
}

// NewFromConfig creates a repository using a existing configuration
func NewFromConfig(config aws.Config, service string) *Serializer {
	return &Serializer{config: config, service: service,
		tier: types.ParameterTierStandard}
}

// New creates a repository using the default AWS configuration
func New(service string) (*Serializer, error) {
	awscfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		return &Serializer{}, errors.Wrapf(err, "Failed to load AWS config")
	}

	return &Serializer{config: awscfg, service: service,
		tier: types.ParameterTierStandard}, nil
}

// Get parameters from the parameter store and populates the node graph with values.
// Any fields that was not able to be set is reported in the FullNameField string map.
// FullNameField do not include those fields filtered out in exclusion filter.
func (p *Serializer) Get(node *parser.StructNode,
	filter *support.FieldFilters) (map[string]support.FullNameField, error) {

	m := map[string]*parser.StructNode{}
	parser.NodesToParameterMap(node, m, filter, []string{"pms"})
	paths := parser.ExtractPaths(m)
	isSecure := isSecure(node)

	log.Debug().Str("svc", p.service).
		Str("package", "pms").
		Str("method", "Get").
		Msgf("Fetching %d parameters", len(paths))

	prms := map[string]types.Parameter{}
	invalid := []string{}

	for len(paths) > 0 {
		n := len(paths)
		if n > maxNamesInOneRead {
			n = maxNamesInOneRead
		}

		read, missing, err := p.getFromAws(&ssm.GetParametersInput{
			Names:          paths[:n],
			WithDecryption: aws.Bool(isSecure),
		})
		if err != nil {
			return nil, err
		}

		for name, prm := range read {
			prms[name] = prm
		}

		invalid = append(invalid, missing...)
		paths = paths[n:]
	}

	im := p.handleInvalidRequestParameters(invalid, m, "find")
	err := p.populate(node, prms)

	return im, err
}

func isSecure(node *parser.StructNode) bool {
	if node.HasChildren() {
		for _, n := range node.Childs {
			if isSecure(&n) {
				return true
			}
		}
	}

	if tag, ok := ToPmsTag(node); ok {
		return tag.Secure()
	}

	return false
}

// Upsert stores the node values (after filter is applied). If any
// error occurs it will return that in the support.FullNameField.Error
// field. Thus it is possible to track which fields did not get written
// to the Parameter store and hence needs to be handeled.
func (p *Serializer) Upsert(node *parser.StructNode,
	filter *support.FieldFilters) map[string]support.FullNameField {

	m := map[string]*parser.StructNode{}
	parser.NodesToParameterMap(node, m, filter, []string{"pms"})

	im := map[string]support.FullNameField{}
	if len(m) == 0 {
		return im
	}
	params := p.toPutParameters(m)
	client := ssm.NewFromConfig(p.config)

	for _, prm := range params {

		tags := prm.Tags
		prm.Tags = nil

		_, err := client.PutParameter(context.Background(), &prm)

		if err != nil {

			im[node.FqName] = p.createFullNameFieldNode(*prm.Name, err, m[*prm.Name])
			log.Debug().Str("svc", p.service).Msgf("Failed to write %s", m[*prm.Name].FqName)

		} else {

			log.Debug().Str("svc", p.service).Msgf("Successfully wrote %s", m[*prm.Name].FqName)

			if len(tags) > 0 {

				_, err := client.AddTagsToResource(context.Background(), &ssm.AddTagsToResourceInput{
					ResourceId:   prm.Name,
					ResourceType: types.ResourceTypeForTaggingParameter,
					Tags:         tags,
				})

				if err != nil {

					im[node.FqName] = p.createFullNameFieldNode(*prm.Name, err, m[*prm.Name])
					log.Debug().Str("svc", p.service).Msgf("Failed to write tags on %s", m[*prm.Name].FqName)

				} else {

					log.Debug().Str("svc", p.service).Msgf("Successfully wrote tags on %s", m[*prm.Name].FqName)

				}
			} else {

				log.Debug().Str("svc", p.service).Msgf("No tags to add to %s - skipping", m[*prm.Name].FqName)

			}
		}

	}

	return im
}

func (p *Serializer) handleInvalidRequestParameters(
	invalid []string,
	m map[string]*parser.StructNode,
	operation string) map[string]support.FullNameField {

	im := map[string]support.FullNameField{}

	if len(invalid) > 0 {

		for _, name := range invalid {

			if val, ok := m[name]; ok {

				im[val.FqName] = support.FullNameField{RemoteName: val.Tag["pms"].GetFullName(),
					LocalName: val.FqName, Field: val.Field, Value: val.Value}

			} else {

				log.Warn().Str("service", p.service).Msgf("Could not %s a parameter in node map", operation)

			}
		}
	}

	if len(im) > 0 {

		for key := range im {

			log.Debug().Msgf("not %s - %s", operation, key)

		}

	}

	return im
}

func (p *Serializer) populate(node *parser.StructNode, params map[string]types.Parameter) error {

	node.EnsureInstance(false)

	if tag, ok := node.Tag["pms"]; ok {

		if val, ok := params[tag.GetFullName()]; ok {

			if tag.GetFullName() != "" {

				common.SetStructValueFromString(node, *val.Name, *val.Value)

			}

		}

	}

	if node.HasChildren() {

		for _, n := range node.Childs {

			p.populate(&n, params)

		}

	}

	return nil
}
