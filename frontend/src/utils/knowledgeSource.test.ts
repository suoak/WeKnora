import assert from 'node:assert/strict'
import test from 'node:test'
import { knowledgeSourceLabel } from './knowledgeSource'

test('list and card source summaries cover connector, personal, API and upload channels', () => {
  const t = (key: string) => key
  for (const [channel, key] of [['gitlab', 'channelGitLab'], ['feishu_drive', 'channelFeishuDrive'],
    ['feishu', 'channelFeishu'], ['confluence', 'channelConfluence'], ['web', 'channelUpload'], ['api', 'channelApi']]) {
    assert.equal(knowledgeSourceLabel({ channel }, t, 'zh-CN'), 'knowledgeBase.' + key)
  }
  assert.equal(knowledgeSourceLabel({ channel: 'feishu_personal' }, t, 'zh-CN'), '飞书个人文档')
  assert.equal(knowledgeSourceLabel({ type: 'url' }, t, 'en-US'), 'knowledgeBase.channelUrl')
})
