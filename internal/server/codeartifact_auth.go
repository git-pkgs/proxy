package server

import (
	"context"
	"net/url"
	"strings"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/codeartifact"
)

// codeArtifactEndpoint parses a CodeArtifact repository host,
// {domain}-{owner}.d.codeartifact.{region}.amazonaws.com.
func codeArtifactEndpoint(rawURL string) (domain, owner, region string, ok bool) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", "", "", false
	}

	labels := strings.Split(strings.ToLower(parsed.Hostname()), ".")
	if len(labels) < 6 || labels[1] != "d" || labels[2] != "codeartifact" {
		return "", "", "", false
	}
	if suffix := strings.Join(labels[4:], "."); suffix != "amazonaws.com" && suffix != "amazonaws.com.cn" {
		return "", "", "", false
	}

	i := strings.LastIndexByte(labels[0], '-')
	if i < 1 {
		return "", "", "", false
	}
	domain, owner, region = labels[0][:i], labels[0][i+1:], labels[3]
	if len(owner) != 12 || strings.Trim(owner, "0123456789") != "" || region == "" {
		return "", "", "", false
	}
	return domain, owner, region, true
}

// codeArtifactHeader returns the CodeArtifact token for rawURL as Bearer.
// Tokens are cached per domain, owner and region.
func (e *ecrTokens) codeArtifactHeader(rawURL, region string) (name, value string) {
	domain, owner, hostRegion, ok := codeArtifactEndpoint(rawURL)
	if !ok {
		return "", ""
	}
	if region == "" {
		region = hostRegion
	}

	name, value = e.codeArtifact.header(domain + "/" + owner + "/" + region)
	if value == "" {
		return name, value
	}
	return name, "Bearer " + strings.TrimPrefix(value, "Basic ")
}

// fetchCodeArtifactToken gets a token for the domain/owner/region key.
func fetchCodeArtifactToken(ctx context.Context, key string) (string, time.Time, error) {
	parts := strings.SplitN(key, "/", 3)
	domain, owner, region := parts[0], parts[1], parts[2]

	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return "", time.Time{}, err
	}

	out, err := codeartifact.NewFromConfig(cfg).GetAuthorizationToken(ctx, &codeartifact.GetAuthorizationTokenInput{
		Domain:      &domain,
		DomainOwner: &owner,
	})
	if err != nil {
		return "", time.Time{}, err
	}
	if out.AuthorizationToken == nil {
		return "", time.Time{}, nil
	}

	expiresAt := time.Now().Add(ecrDefaultTokenLifetime)
	if out.Expiration != nil {
		expiresAt = *out.Expiration
	}
	return *out.AuthorizationToken, expiresAt, nil
}
