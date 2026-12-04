package server

import (
	"context"
	"strings"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/codeartifact"
	"github.com/git-pkgs/proxy/internal/config"
)

// codeArtifactHeader returns the CodeArtifact token for rawURL as Bearer.
// Tokens are cached per domain, owner and region.
func (e *ecrTokens) codeArtifactHeader(rawURL, region string) (name, value string) {
	domain, owner, hostRegion, ok := config.CodeArtifactEndpoint(rawURL)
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
