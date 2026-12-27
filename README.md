# view-my-batteries (`battery.cciicc.cc`)

같은 ID를 입력한 모든 기기의 배터리 잔량을 실시간으로 한 화면에서 볼 수 있는 웹앱입니다. 별도 로그인이나 앱 설치 없이 브라우저에서 같은 ID로 입장하기만 하면 됩니다.

## 특징

- **실시간 동기화** — Server-Sent Events(SSE)로 기기 상태가 바뀌는 즉시 모든 화면에 반영됩니다.
- **ID 기반 방(room)** — 별도 계정 없이 원하는 ID(영문/숫자/`-`/`_`, 1~64자)를 방 이름처럼 사용합니다.
- **실시간 접속 상태** — 각 기기의 SSE 연결 자체를 접속 신호로 사용해 탭을 닫거나 네트워크가 끊기는 즉시 "오프라인"으로 바뀝니다. 오프라인 기기는 "마지막 접속 n분 전"과 함께 10분간 표시된 뒤 자동으로 정리됩니다.
- **최소 정보 수집** — 기기 이름, OS·브라우저 요약, 기기 유형, 배터리 및 접속 상태만 공유합니다. 원본 User-Agent, 화면 해상도, CPU/메모리, 네트워크 품질, 시간대, 탭 열람 상태 등은 수집하지 않습니다.
- **보안 강화** — 기기별 비밀 토큰(`deviceToken`)으로 상태 변조 및 강제 퇴장을 방지하고, SSE 응답에는 HMAC 기반 임시 `publicId`만 노출합니다. IP별 레이트 리밋, SSE 동시 연결 제한, 엄격한 CSP(`unsafe-inline` 제거), `Origin` 검증을 적용했습니다.
- **`cciicc.cc` 디자인 시스템** — 불필요한 그림자·블러·그라디언트를 걷어낸 모노크롬 Zinc + Teal 팔레트와 선명한 테두리를 적용하고 라이트/다크 모드를 자동 지원합니다.

## 주요 기능

- **입장 및 ID 복사**: ID 검증 및 인라인 오류 표시, 대시보드 상단 `ID 복사` 버튼
- **기기 이름 즉시 변경**: 방에서 나갔다 들어오지 않고 `이 기기` 카드의 `이름 변경` 버튼으로 바로 수정
- **배터리 상태 시각화 및 자체 추정**: 잔량별 색상 구분(Teal 51~100%, Amber 21~50%, Danger 20% 이하), 저배터리(20% 이하·방전) 카드 강조, OS 예상 시간에 의존하지 않는 순수 서버 메모리 기반 남은 시간 추정(시간 감쇠 가중 평균, 충전 80~100% CC-CV 감속 보정, 실시간 지연 보정, 충전 중 순방전 감지) 및 실측 기반 소수점 2자리 실시간 보간(속도 `%/h`·안정성 표시 포함)
- **화면 꺼짐 방지(Screen Wake Lock)**: 앱을 보고 있는 동안 화면이 꺼지지 않도록 Screen Wake Lock을 자동 유지하고, 탭 복귀 시 자동으로 다시 획득
- **PWA 지원**: `manifest.webmanifest`, 아이콘, 서비스 워커(`/sw.js`)를 포함해 모바일·데스크톱 홈 화면에 독립 앱으로 설치 가능
- **오프라인 기기 필터**: `오프라인 숨기기` 토글로 온라인 기기만 집중 확인
- **배터리 없는 기기 지원**: 데스크톱 PC나 Battery Status API를 지원하지 않는 브라우저는 접속 상태와 OS·브라우저 요약만 표시
- **접근성**: 네이티브 `<dialog>` 모달, 시맨틱 랜드마크, `aria-live` 알림, 명확한 `:focus-visible` 포커스 링, 모바일 터치 영역 최적화

> 배터리 정보는 [Battery Status API](https://developer.mozilla.org/en-US/docs/Web/API/Battery_Status_API)를 사용합니다. Chrome/Edge(데스크톱·Android) 등 일부 브라우저에서만 지원되며, Safari·Firefox·iOS 계열 브라우저나 배터리가 없는 기기에서는 배터리 수치 대신 접속 상태와 기기 요약만 표시됩니다.

## 로컬 실행 및 테스트

```bash
go run .
```

기본적으로 `:8080` 포트에서 실행됩니다. `ADDR` 환경 변수로 리스닝 주소를 바꿀 수 있습니다.

```bash
ADDR=:3000 go run .
```

테스트 실행:

```bash
go vet ./...
go test -v ./...
```

## 빌드

정적 파일(`static/`)은 `go:embed`로 바이너리에 포함되므로, 아래 명령 하나로 단일 실행 파일을 빌드할 수 있습니다.

```bash
go build -o view-my-batteries .
```

## API

| Method | Path | 설명 |
| --- | --- | --- |
| `POST` | `/api/battery` | 기기의 배터리 상태와 최소 기기 정보(`info`)를 등록/갱신합니다. `deviceToken`으로 소유권을 검증하고 `publicId`를 반환합니다. |
| `POST` | `/api/leave` | `deviceToken` 검증 후 기기를 방에서 제거합니다. |
| `GET`  | `/api/stream?roomId=<id>&deviceId=<id>` | 해당 방의 기기 목록 변경을 SSE로 구독합니다. 응답에는 원본 `deviceId` 대신 `publicId`만 포함됩니다. |

모든 상태는 프로세스 메모리에만 존재하며, 서버를 재시작하면 초기화됩니다.

## 기술 스택

- 백엔드: Go (표준 라이브러리 `net/http`만 사용, 외부 의존성 없음)
- 프런트엔드: 순수 HTML/CSS/JavaScript + PWA (`static/index.html`, `static/app.css`, `static/app.js`, `static/sw.js`, `static/manifest.webmanifest`)
