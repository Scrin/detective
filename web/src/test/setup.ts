import '@testing-library/jest-dom/vitest'
import { cleanup } from '@testing-library/react'
import { afterEach } from 'vitest'

// Without Vitest's globals, Testing Library can't register its own cleanup: each test gets a fresh document.
afterEach(cleanup)

// jsdom lays nothing out, so it has no scrolling: the evidence chips scroll their item into view.
Element.prototype.scrollIntoView = () => {}
