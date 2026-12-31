package server

import (
	"context"
	"net/http"
	"strings"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/controller/humanidentity"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// matrixRoomSender is the subset of matrix.Client used by the IM deliverer
// (kept narrow so delivery tests use a small fake).
type matrixRoomSender interface {
	JoinRoom(ctx context.Context, roomID, userToken string) error
	SendMessage(ctx context.Context, roomID, token, body string) error
}

// MatrixDeliverer injects inbound IM messages into existing AgentTeams
// Matrix rooms as an existing Human identity. It does not create a second
// identity system: the Human CR and its identity source provide the Matrix
// account and access token.
type MatrixDeliverer struct {
	client    client.Client
	namespace string
	sender    matrixRoomSender
	tokenFor  func(ctx context.Context, humanName string) (string, error)
}

// NewMatrixDeliverer builds the production deliverer from ServerDeps.
func NewMatrixDeliverer(deps ServerDeps) *MatrixDeliverer {
	d := &MatrixDeliverer{
		client:    deps.Client,
		namespace: deps.Namespace,
	}
	if deps.MatrixClient != nil {
		d.sender = deps.MatrixClient
	}
	if deps.Provisioner != nil && deps.Client != nil {
		prov := deps.Provisioner
		d.tokenFor = func(ctx context.Context, humanName string) (string, error) {
			var human v1beta1.Human
			if err := deps.Client.Get(ctx, client.ObjectKey{Namespace: deps.Namespace, Name: humanName}, &human); err != nil {
				return "", err
			}
			resolved, err := humanidentity.ResolveHuman(&human.Spec, human.Name, humanidentity.Deps{
				Provisioner: prov,
				Domain:      "",
			})
			if err != nil {
				return "", err
			}
			return resolved.Source.EnsureUserToken(ctx, &human.Spec, &human.Status, human.Name)
		}
	}
	return d
}

// DeliverInbound resolves the route target room and acting Human, joins and
// injects the message as that Human.
func (d *MatrixDeliverer) DeliverInbound(ctx context.Context, delivery im.InboundDelivery) (im.DeliveryReceipt, error) {
	if d.client == nil {
		return im.DeliveryReceipt{}, im.Errorf(http.StatusServiceUnavailable, "Kubernetes 客户端不可用")
	}
	roomID, err := d.resolveRoom(ctx, delivery.Route.Target)
	if err != nil {
		return im.DeliveryReceipt{}, err
	}
	humanName, humanMatrixID, err := d.resolveHuman(ctx, delivery.Route.Target, delivery.Platform, delivery.Message.SenderID)
	if err != nil {
		return im.DeliveryReceipt{}, err
	}
	if d.sender == nil {
		return im.DeliveryReceipt{}, im.Errorf(http.StatusServiceUnavailable, "Matrix 消息通道未就绪")
	}
	if d.tokenFor == nil {
		return im.DeliveryReceipt{}, im.Errorf(http.StatusServiceUnavailable, "Human Matrix 凭据通道未就绪")
	}
	token, err := d.tokenFor(ctx, humanName)
	if err != nil {
		return im.DeliveryReceipt{}, im.Errorf(http.StatusBadGateway, "获取 Human Matrix 令牌失败：%v", err)
	}
	if strings.TrimSpace(token) == "" {
		return im.DeliveryReceipt{}, im.Errorf(http.StatusBadGateway, "Human %s 没有可用的 Matrix 令牌", humanName)
	}
	if err := d.sender.JoinRoom(ctx, roomID, token); err != nil {
		return im.DeliveryReceipt{}, im.Errorf(http.StatusBadGateway, "Human 加入目标房间失败：%v", err)
	}
	if err := d.sender.SendMessage(ctx, roomID, token, delivery.Message.Text); err != nil {
		return im.DeliveryReceipt{}, im.Errorf(http.StatusBadGateway, "写入 Matrix 房间失败：%v", err)
	}
	return im.DeliveryReceipt{RoomID: roomID, SenderMatrixUserID: humanMatrixID, HumanName: humanName}, nil
}

func (d *MatrixDeliverer) resolveRoom(ctx context.Context, target im.RouteTarget) (string, error) {
	switch target.Kind {
	case "room":
		if !strings.HasPrefix(target.Name, "!") {
			return "", im.Errorf(http.StatusBadRequest, "无效的 Matrix 房间 ID")
		}
		return target.Name, nil
	case "team":
		var team v1beta1.Team
		if err := d.client.Get(ctx, client.ObjectKey{Namespace: d.namespace, Name: target.Name}, &team); err != nil {
			if apierrors.IsNotFound(err) {
				return "", im.Errorf(http.StatusNotFound, "目标 Team 不存在：%s", target.Name)
			}
			return "", im.Errorf(http.StatusServiceUnavailable, "读取 Team 失败：%v", err)
		}
		roomID := team.Status.TeamRoomID
		if strings.EqualFold(target.Room, "leader-dm") {
			roomID = team.Status.LeaderDMRoomID
		}
		if roomID == "" {
			return "", im.Errorf(http.StatusConflict, "Team %s 的会话房间尚未就绪", target.Name)
		}
		return roomID, nil
	case "worker":
		var worker v1beta1.Worker
		if err := d.client.Get(ctx, client.ObjectKey{Namespace: d.namespace, Name: target.Name}, &worker); err != nil {
			if apierrors.IsNotFound(err) {
				return "", im.Errorf(http.StatusNotFound, "目标 Worker 不存在：%s", target.Name)
			}
			return "", im.Errorf(http.StatusServiceUnavailable, "读取 Worker 失败：%v", err)
		}
		if worker.Status.RoomID == "" {
			return "", im.Errorf(http.StatusConflict, "Worker %s 的会话房间尚未就绪", target.Name)
		}
		return worker.Status.RoomID, nil
	default:
		return "", im.Errorf(http.StatusBadRequest, "不支持的路由目标类型：%s", target.Kind)
	}
}

// resolveHuman returns the existing Human CR name and Matrix user ID used as
// the message sender. An explicit route target.human wins; otherwise the Human
// whose spec.identitySource matches (platform, senderId) is reused.
func (d *MatrixDeliverer) resolveHuman(ctx context.Context, target im.RouteTarget, platform, senderID string) (string, string, error) {
	if name := strings.TrimSpace(target.Human); name != "" {
		var human v1beta1.Human
		if err := d.client.Get(ctx, client.ObjectKey{Namespace: d.namespace, Name: name}, &human); err != nil {
			if apierrors.IsNotFound(err) {
				return "", "", im.Errorf(http.StatusNotFound, "目标 Human 不存在：%s", name)
			}
			return "", "", im.Errorf(http.StatusServiceUnavailable, "读取 Human 失败：%v", err)
		}
		if human.Status.MatrixUserID == "" {
			return "", "", im.Errorf(http.StatusConflict, "Human %s 尚未完成 Matrix 账号初始化", name)
		}
		return name, human.Status.MatrixUserID, nil
	}
	var humans v1beta1.HumanList
	if err := d.client.List(ctx, &humans, client.InNamespace(d.namespace)); err != nil {
		return "", "", im.Errorf(http.StatusServiceUnavailable, "读取 Human 列表失败：%v", err)
	}
	aliases := identityIssuerAliases(platform)
	var matched []v1beta1.Human
	for i := range humans.Items {
		h := &humans.Items[i]
		if h.Spec.IdentitySource == nil {
			continue
		}
		if !matchesIssuer(h.Spec.IdentitySource.Issuer, aliases) || h.Spec.IdentitySource.Subject != senderID {
			continue
		}
		matched = append(matched, *h)
	}
	if len(matched) == 0 {
		return "", "", im.Errorf(http.StatusForbidden, "IM 发送者未绑定到现有 Human 用户，请在路由中配置 target.human 或先同步身份")
	}
	if len(matched) > 1 {
		return "", "", im.Errorf(http.StatusConflict, "IM 发送者匹配到多个 Human 用户，请显式配置路由 target.human")
	}
	human := matched[0]
	if human.Status.MatrixUserID == "" {
		return "", "", im.Errorf(http.StatusConflict, "Human %s 尚未完成 Matrix 账号初始化", human.Name)
	}
	return human.Name, human.Status.MatrixUserID, nil
}

func identityIssuerAliases(platform string) []string {
	switch platform {
	case im.PlatformWeCom:
		return []string{"wecom", "wecom_app", "企业微信"}
	case im.PlatformDingTalk:
		return []string{"dingtalk", "钉钉"}
	case im.PlatformFeishu:
		return []string{"feishu", "lark", "飞书"}
	case im.PlatformWeChatOfficial:
		return []string{"wechat_official", "wechat", "weixin", "微信公众号", "微信"}
	default:
		return []string{platform}
	}
}

func matchesIssuer(issuer string, aliases []string) bool {
	for _, a := range aliases {
		if strings.EqualFold(strings.TrimSpace(issuer), a) {
			return true
		}
	}
	return false
}

var _ im.Deliverer = (*MatrixDeliverer)(nil)
