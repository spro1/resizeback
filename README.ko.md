# resizeback

[![ci](https://github.com/spro1/resizeback/actions/workflows/ci.yaml/badge.svg)](https://github.com/spro1/resizeback/actions/workflows/ci.yaml)
[![release](https://img.shields.io/github/v/release/spro1/resizeback)](https://github.com/spro1/resizeback/releases/latest)
[![status](https://img.shields.io/badge/status-alpha-orange)](ROADMAP.md)
[![license](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)

[English](README.md) | **한국어** · [5분 만에 해 보기](#5분-만에-해-보기)

리소스 추천값을 Git에 pull request로 되돌려 쓰는 쿠버네티스 오퍼레이터.

Vertical Pod Autoscaler는 워크로드가 실제로 얼마나 쓰는지 안다. 하지만 GitOps 환경에서는 그 값을 쓸 수 없다. 파드를 직접 바꾸면 클러스터가 Git과 어긋나고, CD 도구가 옛 값을 되돌려 놓는다. 그래서 추천값은 대시보드에만 남고, 누군가 values 파일을 손으로 고치거나 아무도 고치지 않는다.

resizeback은 이 고리를 GitOps 방식으로 닫는다. 컨테이너의 `resources`가 어느 파일에서 오는지 찾아 그 값만 고치고, 렌더링해서 고친 결과가 의도와 정확히 같은지 확인한 뒤 pull request를 연다. 사람이 머지하고 CD 도구가 동기화하기 전까지 클러스터는 바뀌지 않는다.

- **실제 소스를 고친다**: Helm values 파일, Kustomize 패치, 일반 매니페스트. Helm은 컨테이너에 해당하는 values 키를 이름으로 짐작하지 않고 렌더링으로 찾는다.
- **파일은 그대로 둔다**: 주석, 순서, 서식은 유지하고 값만 바꾼다.
- **확실하지 않으면 거절한다**: 고친 내용이 맞다고 증명하지 못하면 pull request를 열지 않고 이유를 남긴다.
- **클러스터에는 손대지 않는다**: 워크로드와 추천값을 읽기만 하고, 쓰는 것은 자기 리소스뿐이다.

상태: 알파(`v1alpha1`). dry-run 모드로 시작하길 권한다.

## pull request 예시

오퍼레이터가 Helm values 파일에 실제로 연 PR이다([데모 PR 세 개](docs/demo.md)). 값만 바뀌고 주석과 배치는 그대로다.

```diff
 api:
   # Sized for the launch-day peak. Nobody has looked at it since.
   resources:
     requests:
-      cpu: 500m      # per pod
-      memory: 512Mi
+      cpu: 250m      # per pod
+      memory: 384Mi
     limits:
       cpu: "1"
       memory: 1Gi
```

## 5분 만에 해 보기

[kind](https://kind.sigs.k8s.io/), Helm, Docker가 필요하고 Git 자격 증명은 필요 없다. 정책이 이 저장소의 [데모 소스](demo)를 대상으로 dry-run 모드로 돌기 때문에 어디에도 push하지 않는다.

```sh
kind create cluster --name resizeback-demo
helm install metrics-server metrics-server --repo https://kubernetes-sigs.github.io/metrics-server \
  -n kube-system --set 'args={--kubelet-insecure-tls}'
helm install vpa vertical-pod-autoscaler --repo https://kubernetes.github.io/autoscaler -n kube-system

# 오퍼레이터
docker build -t resizeback:dev . && kind load docker-image resizeback:dev --name resizeback-demo
kubectl apply -f config/crd -f config/manager.yaml -f config/rbac

# 데모 워크로드와 추천만 하는 VPA
kubectl apply -k demo/kustomize/overlays/prod
kubectl apply -f config/demo/vpa.yaml
kubectl wait --for=condition=RecommendationProvided vpa/prod-web --timeout=5m   # 1분쯤 걸린다

# 워크로드가 Git 어디에 있는지, 그리고 dry-run 정책
kubectl apply -f config/demo/policy.yaml
kubectl wait --for=jsonpath='{.status.lastRunTime}' resizepolicy/demo --timeout=2m
kubectl get resizepolicy,resizeproposal
kubectl get resizeproposal prod-web -o jsonpath='{range .spec.changes[*]}{.field}{"\t"}{.from}{" -> "}{.to}{"\n"}{end}'
```

proposal에는 PR이 `demo/kustomize/overlays/prod/resources.yaml`에서 무엇을 바꿀지가 나온다. 웹 서버가 놀고 있으므로 두 요청값이 모두 내려가는데, 한 번에 CPU는 최대 50%, 메모리는 최대 25%까지만 줄인다.

```
NAME                                    PHASE    PR
resizeproposal.resizeback.io/prod-web   DryRun

requests.cpu     400m -> 200m
requests.memory  400Mi -> 300Mi
```

실제 PR을 받으려면 `SourceBinding`을 내 저장소로 지정하고, 자격 증명 Secret(`config/samples/git-credentials.yaml`)을 추가하고, `dryRun`을 지운다. 정리는 `kind delete cluster --name resizeback-demo`.

## 동작 방식

```
 VPA 추천값 ─────────┐
                     ├─▶ 판단 ─▶ 파일 수정 ─▶ 렌더링·검증 ─▶ pull request ─▶ 머지 ─▶ CD 동기화
 ResizePolicy ───────┘                ▲
                                      │
                     SourceBinding: 워크로드가 Git 어디에 있는지.
                     Argo CD에서 찾거나 직접 작성
```

1. `ResizePolicy` 일정에 맞춰 네임스페이스의 Deployment, StatefulSet, DaemonSet과 그 VPA 추천값을 읽는다.
2. 각 워크로드의 출처인 `SourceBinding`을 찾는다. 워크로드를 관리하는 Argo CD Application에서 찾거나, 직접 작성한 것을 쓴다.
3. 무엇을 제안할지 정한다. 작은 차이는 무시하고, 한 번에 CPU는 50%, 메모리는 25%를 넘게 줄이지 않는다.
4. 저장소를 클론해 값을 고치고 다시 렌더링해서, 대상 컨테이너가 원하는 값을 받았고 다른 것은 움직이지 않았는지 확인한다.
5. 애플리케이션마다 PR을 하나 열거나 이미 열린 PR을 갱신하고, 상태를 `ResizeProposal`에 기록한다. PR을 닫으면 거절로 보고 30일 동안 다시 묻지 않는다. 추천값이 Git과 같아지면 그 워크로드는 PR에서 다시 빠진다.

숫자는 모두 정책별 설정이다. 자세한 내용: [docs/architecture.md](docs/architecture.md).

## 문서

| | |
| --- | --- |
| [docs/usage.md](docs/usage.md) | 설치, 자격 증명, 정책, 바인딩, 결과 읽기, CLI |
| [docs/architecture.md](docs/architecture.md) | 구조, 수정 검증 방식, 새 CD 도구와 Git 호스트를 붙이는 곳 |
| [docs/resolver.md](docs/resolver.md) | 다른 CD 도구 지원하기: Argo CD resolver 둘러보기 |
| [docs/demo.md](docs/demo.md) | 저장소 세 곳에서 돌린 기록과 열린 PR |
| [demo/](demo) | 위에서 쓴 예제 애플리케이션 |

## 비교

| | 추천값 계산 | 워크로드 변경 | GitOps 적합 |
| --- | --- | --- | --- |
| VPA `Auto` 모드 | 함 | 클러스터에서 직접 | 아니오: 클러스터가 Git과 어긋남 |
| VPA `Off` 모드, Goldilocks, KRR | 함 | 안 함: 보고만 하고 사람이 고침 | 예, 손으로 |
| resizeback | 안 함: VPA(CLI에서는 KRR) 값을 씀 | pull request로 | 예 |

추천값을 계산하지 않고, 위 도구들을 대체하지도 않는다. 그 결과물을 마지막 한 단계까지 옮길 뿐이다.

## 오퍼레이터 없이 쓰기

같은 로직을 CI나 빠른 확인용 CLI로, 그리고 쿠버네티스 클라이언트·CD 도구·Git 호스트를 import하지 않는 Go 패키지([`core/`](core))로도 쓸 수 있다.

```sh
go build ./cmd/resizeback
./resizeback detect -chart demo/helm/charts/shop -values demo/helm/charts/shop/values-prod.yaml -release shop
```

```go
src := core.Source{Root: "/path/to/checkout", Path: "charts/shop",
	Release: core.Release{Name: "shop"}, ValueFiles: []string{"values.yaml", "values-prod.yaml"}}

// Git 기준으로 지금 컨테이너가 받는 값
current, err := src.Current("Deployment", "api")

// 그 값을 정하는 파일을 고친다. 렌더링으로 확인되지 않으면 아무것도 쓰지 않는다.
file, err := src.Apply(core.Container{Kind: "Deployment", Name: "api", Container: "api"},
	core.Changes{"requests.cpu": "200m"})
```

## 아직 지원하지 않는 것

Flux, GitLab, Argo CD 멀티 소스 Application, ApplicationSet과 인라인 Helm values, Helm 저장소에서 받는 차트, 오버레이 아래 어디에서도 컨테이너 리소스를 정하지 않는 Kustomize 오버레이, CronJob과 init 컨테이너. [로드맵](ROADMAP.md) 참고.

## 보안

- 오퍼레이터는 콘텐츠와 PR을 쓸 수 있는 Git 자격 증명을 갖는다. 배포 저장소에만 설치한 GitHub App을 권한다.
- 렌더링은 지정한 저장소의 Helm 템플릿과 Kustomize 빌드를 실행하고, 거기서 지정한 차트 의존성과 원격 base를 내려받는다.
- 저장소 URL은 `https://`만 받는다. 경로는 체크아웃 밖으로 나갈 수 없고, 바깥을 가리키는 심볼릭 링크가 있는 저장소는 거절한다.

자세한 내용은 [아키텍처 문서](docs/architecture.md#security-model). 취약점 제보는 [SECURITY.md](SECURITY.md).

## 기여

[`good first issue`](https://github.com/spro1/resizeback/labels/good%20first%20issue) 라벨이 붙은 이슈는 첫 기여에 맞는 크기다. 다른 CD 도구와 Git 호스트 어댑터도 [환영한다](https://github.com/spro1/resizeback/labels/help%20wanted). [CONTRIBUTING.md](CONTRIBUTING.md) 참고.

```sh
make test       # 단위·컨트롤러 테스트. git만 있으면 되고 클러스터는 필요 없다
make generate   # api/ 수정 후: deepcopy, CRD, RBAC
make survey     # 공개 Helm 차트에서 values 키 탐지율 측정
```

## 라이선스

Apache 2.0.
