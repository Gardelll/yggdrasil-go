import assert from 'node:assert/strict'
import test from 'node:test'
import axios from 'axios'
import { JSDOM } from 'jsdom'
import React, { act, useState } from 'react'
import UploadTextureForm from './upload-texture'

const appData = { uuid: 'test-profile', accessToken: 'test-token' }

function Profile() {
  const [skinData, setSkinData] = useState({ skinUrl: '/saved-skin.png', capeUrl: '/saved-cape.png' })
  const [texturePreview, setTexturePreview] = useState(null)
  const displayedSkin = { ...skinData, ...texturePreview }
  return (
    <>
      <output id="displayed-skin">{displayedSkin.skinUrl}</output>
      <output id="displayed-cape">{displayedSkin.capeUrl}</output>
      <button id="refresh" onClick={() => setSkinData({ skinUrl: '/refreshed-skin.png', capeUrl: '/saved-cape.png' })} />
      <UploadTextureForm appData={appData} setSkinData={setSkinData} setTexturePreview={setTexturePreview} />
    </>
  )
}

test('clearing and switching textures restore saved previews without losing a new selection', async t => {
  const { window } = new JSDOM('<div id="root"></div>')
  const previousGlobals = {
    window: globalThis.window,
    document: globalThis.document,
    IS_REACT_ACT_ENVIRONMENT: globalThis.IS_REACT_ACT_ENVIRONMENT,
  }
  Object.assign(globalThis, { window, document: window.document, IS_REACT_ACT_ENVIRONMENT: true })
  const { createRoot } = await import('react-dom/client')
  const root = createRoot(window.document.querySelector('#root'))
  t.after(async () => {
    await act(() => root.unmount())
    Object.assign(globalThis, previousGlobals)
    window.close()
  })

  const revoked = []
  t.mock.method(URL, 'createObjectURL', file => `blob:${file.name}`)
  t.mock.method(URL, 'revokeObjectURL', url => revoked.push(url))
  const fetchProfile = t.mock.method(axios, 'get', async () => { throw new Error('offline') })
  await act(() => root.render(<Profile />))

  const element = selector => window.document.querySelector(selector)
  const click = selector => act(() => element(selector).click())
  const skin = () => element('#displayed-skin').textContent
  const cape = () => element('#displayed-cape').textContent
  const fileInput = element('#file-input-real')
  let files = []
  Object.defineProperties(fileInput, {
    files: { get: () => files },
    value: {
      get: () => files[0]?.name ?? '',
      set: () => { files = [] },
    },
  })
  const select = name => act(() => {
    files = [new window.File(['image'], name, { type: 'image/png' })]
    fileInput.dispatchEvent(new window.Event('change', { bubbles: true }))
  })

  await select('first.png')
  assert.equal(skin(), 'blob:first.png')
  await click('button[aria-label="清空选择"]')
  assert.equal(fileInput.files.length, 0)
  assert.equal(skin(), '/saved-skin.png')
  assert.deepEqual(revoked, ['blob:first.png'])
  assert.equal(fetchProfile.mock.callCount(), 0)

  await select('second.png')
  await click('#refresh')
  assert.equal(skin(), 'blob:second.png')
  assert.equal(fileInput.files[0].name, 'second.png')

  await click('input[value="cape"]')
  assert.equal(skin(), '/refreshed-skin.png')
  assert.equal(fileInput.files.length, 0)
  assert.deepEqual(revoked, ['blob:first.png', 'blob:second.png'])

  await select('cape.png')
  assert.equal(cape(), 'blob:cape.png')
  await click('button[aria-label="清空选择"]')
  assert.equal(cape(), '/saved-cape.png')
  assert.equal(revoked.at(-1), 'blob:cape.png')

  // Deleting a texture while a local preview file is selected must clear the
  // stale preview overlay and revoke its object URL.
  await click('input[value="skin"]')
  await select('stale-skin.png')
  assert.equal(skin(), 'blob:stale-skin.png')
  t.mock.method(axios, 'delete', async () => ({ status: 204 }))
  const deleteBtn = Array.from(window.document.querySelectorAll('button')).find(b => b.textContent.includes('删除材质'))
  await act(async () => {
    deleteBtn.click()
    await Promise.resolve()
  })
  assert.ok(!skin().startsWith('blob:'), `expected preview blob to be cleared after delete, got ${skin()}`)
  assert.equal(revoked.at(-1), 'blob:stale-skin.png')
})
