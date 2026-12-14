/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { describe, expect, test } from 'vitest'

import { channelSchema } from '../../types'
import {
  CHANNEL_FORM_DEFAULT_VALUES,
  channelFormSchema,
  getCreateAllowServiceTierDefault,
  transformChannelToFormDefaults,
  transformFormDataToCreatePayload,
} from '../channel-form'

function savedChannel(type: number, settings: string) {
  return channelSchema.parse({
    name: 'saved',
    type,
    key: '',
    models: 'gpt-5',
    group: 'default',
    settings,
    other: '',
    remark: '',
    id: 9,
    status: 1,
    created_time: 1,
    test_time: 0,
    response_time: 0,
    balance_updated_time: 0,
  })
}

describe('allow_service_tier create default', () => {
  test('new OpenAI channel form submits allow_service_tier true by default', () => {
    const form = channelFormSchema.parse({
      ...CHANNEL_FORM_DEFAULT_VALUES,
      name: 'OpenAI',
      key: 'sk-test',
      models: 'gpt-5',
    })

    expect(form.type).toBe(1)
    const payload = transformFormDataToCreatePayload(form).channel
    expect(JSON.parse(payload.settings ?? '{}')).toMatchObject({
      allow_service_tier: true,
    })
  })

  test.each([
    [1, true],
    [14, false],
    [60, false],
  ])(
    'new channel of type %i starts with allow_service_tier %s',
    (type, expected) => {
      expect(getCreateAllowServiceTierDefault(type)).toBe(expected)
    }
  )

  test('editing an OpenAI channel saved without the key keeps the switch off', () => {
    expect(
      transformChannelToFormDefaults(savedChannel(1, '{"proxy":""}'))
        .allow_service_tier
    ).toBe(false)
  })

  test('editing an OpenAI channel saved with false keeps the switch off', () => {
    expect(
      transformChannelToFormDefaults(
        savedChannel(1, '{"allow_service_tier":false}')
      ).allow_service_tier
    ).toBe(false)
  })
})
