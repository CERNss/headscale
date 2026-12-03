# headscale-plane: two images, one product.
HEADSCALE_UPSTREAM := v0.29.7
HEADPLANE_UPSTREAM := 4d97ffd
PLANE_REV          ?= 1
# Reported version uses semver build metadata so it still compares equal to
# upstream for capability checks; image tags can't contain "+".
VERSION            ?= $(HEADSCALE_UPSTREAM)+plane.$(PLANE_REV)
TAG                ?= $(HEADSCALE_UPSTREAM)-plane.$(PLANE_REV)
PLATFORM           ?= linux/amd64
REGISTRY           ?= headscale-plane

.PHONY: images backend frontend test

images: backend frontend

backend:
	docker buildx build --platform $(PLATFORM) -f docker/headscale.Dockerfile \
	  --build-arg VERSION=$(VERSION) -t $(REGISTRY)/headscale:$(TAG) --load .

frontend:
	docker buildx build --platform $(PLATFORM) --target final \
	  --build-arg HEADPLANE_VERSION=$(TAG) --build-arg IMAGE_TAG=$(TAG) \
	  -t $(REGISTRY)/headplane:$(TAG) --load headplane

test:
	cd headscale && go test ./hscontrol/ -run 'TestWeb|OIDC' -count=1
	cd headplane && pnpm exec vitest run --project unit
