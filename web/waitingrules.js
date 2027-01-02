// 已回覆或失效的卡片不再提供跳轉。
export function waitingItems(items) {
  return Array.from(items).filter(it => it.status === 'Waiting' && ['Approval', 'PlanApproval', 'Question'].includes(it.kind));
}
