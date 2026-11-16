import { Link } from 'react-router'
import { useTitle } from '../lib/hooks'

export default function NotFoundPage() {
  useTitle('Not found')
  return (
    <div className="py-16 text-center">
      <p className="text-lg text-zinc-200">There’s no page here.</p>
      <Link to="/" className="mt-2 inline-block text-indigo-300 hover:text-indigo-200">
        Go to the findings
      </Link>
    </div>
  )
}
